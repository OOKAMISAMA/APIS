---
slug: systemd-service-crash
name: systemd 服务启动失败与崩溃日志分析
description: 当 systemd 托管服务处于 failed/activating 状态、反复重启或异常退出时定位根因
tags:
  - journalctl
  - linux
  - service
  - systemd
---

# 排查目标

在 Linux systemd 托管服务无法启动、频繁崩溃重启或状态异常时，通过只读命令收集单元状态、失败退出码、最近日志及关联依赖/系统事件，快速定位配置错误、端口冲突、权限问题或资源限制。

## 1. 总览失败单元与目标服务状态

先查看全局异常服务清单，再聚焦具体服务单元（将 `nginx.service` 替换为实际故障服务名）：

```bash
systemctl --no-pager --failed list-units
systemctl --no-pager -l status nginx.service
systemctl is-active nginx.service
```

重点关注字段：
- `Active` / `SubState`（如 `failed`、`auto-restart`）
- `Main PID` 与退出状态码（`code=exited, status=...` 或 `code=killed, signal=KILL/SEGV/TERM`）
- `Memory` / `Tasks` 当前使用值与限额线索

## 2. 提取服务近期日志与错误级别过滤

拉取目标单元最近一次启动及近 1 小时日志，并单独筛选错误及以上级别：

```bash
journalctl --no-pager -u nginx.service -n 100
journalctl --no-pager -u nginx.service -p err -n 50
journalctl --no-pager -u nginx.service --since "1 hour ago" -n 100
```

## 3. 核对进程、监听端口与内核关联线索

若日志提示地址占用、文件缺失或被内核终止，交叉核对当前监听端口与内核日志：

```bash
ss -tulnp | head -n 40
dmesg -T | tail -n 40
```

若需核对服务单元配置文件路径（可从 `systemctl status` 的 `Loaded:` 行获取绝对路径），使用只读查看：

```bash
cat /etc/systemd/system/nginx.service
```

## 4. 结论输出与处置建议

汇总以下信息后向管理员汇报，切勿在未审批时直接执行 `systemctl restart` 或修改单元文件：
1. 单元当前状态、退出码/终止信号及重启频率。
2. 日志中最早出现的根因报错原文（而非次生级联报错）。
3. 是否与端口冲突、配置语法错误、依赖未就绪、权限不足或 OOM 相关。
4. 明确且可验证的修复建议（待管理员确认后执行）。
