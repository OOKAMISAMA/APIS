---
slug: linux-disk-inode-full
name: Linux 磁盘空间与 Inode 耗尽定位
description: 当节点磁盘满、写入报错 No space left on device 或 inode 耗尽时定位大目录与已删未释放句柄
tags:
  - disk
  - inode
  - linux
  - storage
---

# 排查目标

在服务报错 `No space left on device`、日志停止写入或磁盘告警触发时，通过纯只读命令区分**块容量（Blocks）耗尽**、**Inode 耗尽**与**文件已删除但进程仍持有句柄（deleted open files）**三类经典根因。

## 1. 检查挂载点容量与 Inode 使用率

同时核对文件系统块容量与 Inode 占比，避免只看 `df -h` 漏判 Inode 满：

```bash
df -hT
df -iT
lsblk -f
```

判定要点：
- 若某挂载点 `Use%` 接近 100%，继续第 2 步定位大目录与大文件。
- 若块空间仍有余量但 `IUse%` 接近 100%，重点排查临时目录、队列/缓存目录或邮件/会话碎片文件堆积。

## 2. 逐层定位大目录占用

从告警挂载点顶层目录开始，使用 `-x` 避免跨文件系统统计，逐级下钻（将目标路径替换为实际高占用挂载点或目录，如 `/`、`/var`、`/var/log`）：

```bash
du -xhd 1 /var | sort -hr | head -n 20
du -xhd 1 /var/log | sort -hr | head -n 20
ls -lhS /var/log | head -n 20
```

检查 systemd journal 日志自身磁盘占用：

```bash
journalctl --disk-usage
```

## 3. 排查「已删除但句柄未释放」幽灵空间

当 `df -h` 显示空间已满但 `du` 统计总和明显偏小时，优先检查被删除但仍被进程打开的文件句柄：

```bash
lsof +L1 | head -n 40
```

重点记录持有大尺寸 `(deleted)` 文件的进程 PID、进程名、打开路径与文件大小。

## 4. 结论输出与处置建议

严禁在未经明确授权的情况下清理日志或删除业务数据；取证完成后按以下结构汇报并给出变更建议：
1. 告警挂载点、文件系统类型、块使用率与 Inode 使用率。
2. Top 占用目录/文件清单及对应业务归属。
3. 是否存在已删除未释放的大文件句柄及对应进程 PID。
4. 建议的温和处置方案（如日志轮转归档、清理过期缓存或平滑重载对应进程释放句柄，均需人工确认后执行）。
