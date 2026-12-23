---
slug: linux-network-connectivity
name: Linux 网络连通性、端口监听与 DNS 诊断
description: 当服务端口不通、上游超时、连接堆积或域名解析失败时执行分层只读网络排查
tags:
  - dns
  - linux
  - network
  - tcp
---

# 排查目标

在接口连接超时、端口拒绝连接（Connection Refused）、跨节点通信异常或 DNS 解析失败时，按「本机监听与连接态 → 网卡与路由 → DNS 解析 → 端到端连通性与 HTTP 探测」四层顺序只读取证。

## 1. 本机端口监听与连接态统计

确认目标服务是否已监听预期 IP（如 `0.0.0.0`、`::` 或仅 `127.0.0.1`）及是否存在 `TIME-WAIT`/`CLOSE-WAIT`/`SYN-RECV` 异常堆积：

```bash
ss -tulnp | head -n 50
ss -s
ss -tan | cut -d ' ' -f 1 | sort | uniq -c | sort -rn | head -n 20
```

## 2. 网卡状态、IP 地址与路由表检查

检查网卡是否 `UP`、存在丢包/错包，以及默认路由与目标网段路由是否符合预期：

```bash
ip -br link show
ip -br addr show
ip -s link show
ip route show
ip neigh show | head -n 30
```

## 3. DNS 配置与域名解析验证

查看系统解析配置并测试目标域名解析耗时与返回记录（将 `example.com` 替换为实际目标域名）：

```bash
cat /etc/resolv.conf
cat /etc/hosts
dig +time=3 +tries=1 example.com
nslookup example.com
```

## 4. 端到端链路与只读 HTTP HEAD 探测

使用有界发包次数的 `ping`、路径追踪与只读 `curl -I` 探测服务响应头（将目标地址替换为实际故障目标）：

```bash
ping -c 4 127.0.0.1
tracepath -n 1.1.1.1
curl -I -sS --max-time 5 http://127.0.0.1:80/
```

## 5. 结论输出与处置建议

输出分层排查结论，清晰区分：
1. 本机进程未监听或仅绑定 loopback 导致外部不可达。
2. 连接状态异常（如大量 `CLOSE-WAIT` 指向应用未关闭连接）。
3. 网卡丢包、路由缺失或 DNS 解析异常。
4. 远端节点或中间防火墙/安全组拦截，并给出下一步验证或修复建议。
