---
slug: linux-high-load-oom
name: Linux 高负载与 OOM 排查
description: 当节点 CPU 飙升、Load 异常或进程疑似被 OOM Killer 终止时按此流程只读取证
tags:
  - cpu
  - linux
  - memory
  - oom
  - performance
---

# 排查目标

在 Linux 节点出现平均负载（Load Average）异常升高、CPU 利用率打满、系统卡顿或关键进程突发退出疑似遭遇 OOM Killer 时，通过纯只读命令快速定位资源瓶颈与罪魁进程。

## 1. 快速基线采样

先核对 CPU 核数、当前负载、内存余量与整体调度压力，判断是 CPU 密集型、I/O 等待型还是内存耗尽引发抖动：

```bash
uptime
nproc
free -h
vmstat 1 5
```

判定要点：
- 若 1/5/15 分钟 Load 持续高于 `nproc` 核数，结合 `vmstat` 的 `r`（运行队列）、`b`（不可中断阻塞，多为磁盘 I/O）、`wa`（I/O 等待百分比）与 `si`/`so`（Swap 换入换出）区分瓶颈维度。

## 2. CPU 与内存热点进程定位

按 CPU 与 RSS 内存分别截取 Top 进程快照（仅使用非交互批处理模式）：

```bash
top -b -n 1 | head -n 30
ps -eo pid,ppid,user,stat,%cpu,%mem,rss,vsz,etime,comm --sort=-%cpu | head -n 20
ps -eo pid,ppid,user,stat,%cpu,%mem,rss,vsz,etime,comm --sort=-%mem | head -n 20
```

若怀疑存在大量 `D` 状态（不可中断睡眠）或僵尸进程（`Z`）：

```bash
ps -eo pid,stat,wchan:24,comm | grep -E " [DZ]" | head -n 30
```

## 3. OOM Killer 与内核压力取证

检索内核环形缓冲区与系统日志中的 OOM 击杀记录，以及内存统计与 PSI（若内核启用）指标：

```bash
dmesg -T | grep -iE "out of memory|killed process|oom-killer|oom_reaper" | tail -n 40
journalctl -k --no-pager -n 100 | grep -iE "oom|killed process|memory" | tail -n 40
cat /proc/meminfo | head -n 30
cat /proc/pressure/memory
```

## 4. 结论输出与处置建议

汇总汇报以下四项事实后再向管理员提出后续建议（涉及重启、限流、调整 `MemoryMax` 或终止进程等变更操作须经管理员审批）：
1. 负载类型归因：CPU 计算打满 / 磁盘 I/O 阻塞（`wa`/`b` 高）/ 内存紧张或 Swap 抖动。
2. Top 热点进程：PID、进程名、运行时长、CPU/RSS 占用。
3. OOM 证据链：被杀进程名、PID、触发时间、当时内存/cgroup 限制线索。
4. 风险最低的下一步排查或缓解建议。
