import type {
  CommandExecutionDTO,
  LLMProviderDTO,
  MessageDTO,
  NodeDTO,
  PendingApprovalDTO,
  SessionDTO,
} from "@/lib/api";
import type { BackendSessionNodeBinding } from "@/pages/workbench/types";

export interface DemoWorkbenchDataset {
  nodes: NodeDTO[];
  providers: LLMProviderDTO[];
  sessions: SessionDTO[];
  activeSessionId: string;
  sessionNodesBySession: Record<string, BackendSessionNodeBinding[]>;
  messagesBySession: Record<string, MessageDTO[]>;
  executionsBySession: Record<string, CommandExecutionDTO[]>;
  approvalsBySession: Record<string, PendingApprovalDTO[]>;
  stepLimitBySession: Record<
    string,
    { reached: boolean; stepsUsed: number; maxSteps: number }
  >;
}

const isoAgo = (minutesAgo: number) =>
  new Date(Date.now() - minutesAgo * 60 * 1000).toISOString();

const EXIT_ZERO_LONG_LOG = [
  "\x1b[32m●\x1b[0m postgresql.service - PostgreSQL RDBMS (16-main)",
  "     Loaded: loaded (/lib/systemd/system/postgresql.service; enabled)",
  "     Active: \x1b[1;32mactive (running)\x1b[0m since Fri 2026-11-27 01:12:04 UTC; 8h ago",
  "   Main PID: 2184 (postgres)",
  "      Tasks: 14 (limit: 9412)",
  "     Memory: 1.4G (peak: 1.9G)",
  "        CPU: 14min 22.841s",
  "     CGroup: /system.slice/postgresql.service",
  "             ├─2184 /usr/lib/postgresql/16/bin/postgres -D /var/lib/postgresql/16/main",
  "             ├─2187 postgres: 16/main: checkpointer",
  "             ├─2188 postgres: 16/main: background writer",
  "             ├─2190 postgres: 16/main: walwriter",
  "             ├─2191 postgres: 16/main: autovacuum launcher",
  "             └─2192 postgres: 16/main: logical replication launcher",
  "\x1b[33mNov 27 09:42:11 db-01 postgres[2184]: [42-1] FATAL:  no pg_hba.conf entry for host \"10.0.0.10\", user \"app_rw\", database \"orders\"\x1b[0m",
  "\x1b[33mNov 27 09:42:15 db-01 postgres[2184]: [43-1] FATAL:  no pg_hba.conf entry for host \"10.0.0.10\", user \"app_rw\", database \"orders\"\x1b[0m",
  "\x1b[36mHINT:  Verify /etc/postgresql/16/main/pg_hba.conf and reload PostgreSQL.\x1b[0m",
  "Listening on 10.0.1.20:5432 (IPv4) — 18 lines captured.",
].join("\n");

const APP_SS_LONG_LOG = [
  "State      Recv-Q Send-Q   Local Address:Port      Peer Address:Port   Process",
  "\x1b[32mLISTEN\x1b[0m     0      4096     0.0.0.0:443             0.0.0.0:*           users:((\"nginx\",pid=1402,fd=6))",
  "\x1b[32mLISTEN\x1b[0m     0      4096     127.0.0.1:8080          0.0.0.0:*           users:((\"orders-api\",pid=3318,fd=8))",
  "\x1b[31mSYN-SENT\x1b[0m   0      1        10.0.0.10:51284         10.0.1.20:5432      users:((\"orders-api\",pid=3318,fd=15))",
  "\x1b[33mTIME-WAIT\x1b[0m  0      0        10.0.0.10:51270         10.0.1.20:5432",
  "\x1b[33mTIME-WAIT\x1b[0m  0      0        10.0.0.10:51272         10.0.1.20:5432",
  "\x1b[33mTIME-WAIT\x1b[0m  0      0        10.0.0.10:51274         10.0.1.20:5432",
  "\x1b[33mTIME-WAIT\x1b[0m  0      0        10.0.0.10:51278         10.0.1.20:5432",
  "\x1b[33mTIME-WAIT\x1b[0m  0      0        10.0.0.10:51280         10.0.1.20:5432",
  "\x1b[33mTIME-WAIT\x1b[0m  0      0        10.0.0.10:51281         10.0.1.20:5432",
  "\x1b[33mTIME-WAIT\x1b[0m  0      0        10.0.0.10:51282         10.0.1.20:5432",
  "\x1b[31mERROR\x1b[0m      pq: no pg_hba.conf entry for host 10.0.0.10 (retry #14)",
].join("\n");

const LIVE_ANSI_STREAM_OUTPUT = [
  "\x1b[36m[09:51:02]\x1b[0m Probing upstream gateway \x1b[1m10.0.0.5:9443\x1b[0m ...",
  "\x1b[32m[09:51:03] OK\x1b[0m TLS 1.3 handshake passed (cipher=TLS_AES_256_GCM_SHA384, rtt=2.4ms)",
  "\x1b[32m[09:51:04] OK\x1b[0m Relay tunnel forwarding -> db-01 (10.0.1.20)",
  "\x1b[33m[09:51:05] WARN\x1b[0m Connection pool saturation at 82% on orders-api",
  "\x1b[34m[09:51:06] INFO\x1b[0m Tailing /var/log/nginx/error.log (streaming live...)",
].join("\n");

const FAILED_STDERR_OUTPUT = [
  "\x1b[1;31mpsql: error:\x1b[0m connection to server at \"10.0.1.20\", port 5432 failed:",
  "\x1b[31mFATAL:  no pg_hba.conf entry for host \"10.0.0.10\", user \"app_rw\", database \"orders\", SSL on\x1b[0m",
  "exit status 2",
].join("\n");

export function createDemoWorkbenchDataset(): DemoWorkbenchDataset {
  const nodes: NodeDTO[] = [
    {
      id: "node_app01",
      name: "app-01",
      status: "online",
      connect_mode: "direct",
      internal_ip: "10.0.0.10",
      public_ip: "47.98.112.10",
      os_info: "Ubuntu 24.04 LTS",
      tags: ["prod", "web", "orders"],
      node_context:
        "核心应用节点：Nginx 1.26 + Go orders-api\n日志路径：/var/log/nginx/error.log\n配置路径：/etc/nginx/conf.d/orders.conf",
      metrics: { cpu_pct: 22.4, mem_pct: 54.8, disk_pct: 41.2, load_1m: 0.68 },
      last_heartbeat_at: isoAgo(0),
      created_at: isoAgo(6000),
    },
    {
      id: "node_db01",
      name: "db-01",
      status: "online",
      connect_mode: "relay",
      via_relay_node_id: "node_gw01",
      internal_ip: "10.0.1.20",
      os_info: "Ubuntu 22.04 LTS",
      tags: ["prod", "db", "postgres"],
      node_context:
        "PostgreSQL 16 主库（隔离内网，经由 gw-01 中继接入）\n配置：/etc/postgresql/16/main/pg_hba.conf\n⚠ 严禁直接 kill postgres 主进程，变更配置请优先使用 reload",
      metrics: { cpu_pct: 38.2, mem_pct: 86.5, disk_pct: 71.0, load_1m: 1.92 },
      last_heartbeat_at: isoAgo(0),
      created_at: isoAgo(6000),
    },
    {
      id: "node_gw01",
      name: "gw-01",
      status: "online",
      connect_mode: "direct",
      relay_listen_addr: "10.0.0.5:9443",
      internal_ip: "10.0.0.5",
      public_ip: "47.98.112.5",
      os_info: "Debian 12",
      tags: ["prod", "relay", "edge"],
      node_context:
        "内网中继跳板节点（L4 TLS 盲转发），承载 db-01 与 cache-01。",
      metrics: { cpu_pct: 11.0, mem_pct: 31.4, disk_pct: 25.0, load_1m: 0.21 },
      downstream_count: 2,
      last_heartbeat_at: isoAgo(0),
      created_at: isoAgo(7000),
    },
    {
      id: "node_cache01",
      name: "cache-01",
      status: "relay_lost",
      connect_mode: "relay",
      via_relay_node_id: "node_gw01",
      internal_ip: "10.0.1.35",
      os_info: "Ubuntu 22.04 LTS",
      tags: ["prod", "redis"],
      node_context: "Redis 7.2 缓存节点（内网隔离）",
      metrics: { cpu_pct: 4.1, mem_pct: 91.2, disk_pct: 18.0 },
      last_heartbeat_at: isoAgo(12),
      created_at: isoAgo(5000),
    },
    {
      id: "node_worker02",
      name: "worker-02",
      status: "offline",
      connect_mode: "direct",
      internal_ip: "10.0.0.42",
      os_info: "Rocky Linux 9",
      tags: ["staging", "worker"],
      node_context: "异步任务队列节点（当前停机维护）",
      metrics: { cpu_pct: 0, mem_pct: 0, disk_pct: 62.0 },
      last_heartbeat_at: isoAgo(180),
      created_at: isoAgo(8000),
    },
  ];

  const providers: LLMProviderDTO[] = [
    {
      id: "llm_deepseek_v3",
      name: "DeepSeek-V3",
      provider_type: "deepseek",
      wire_api: "openai_chat",
      auth_type: "api_key",
      base_url: "https://api.deepseek.com",
      model_id: "deepseek-chat",
      temperature: 0.1,
      max_tool_steps: 15,
      is_default: true,
      api_key_set: true,
      api_key_masked: "sk-****8f2a",
      oauth_connected: false,
      oauth_account_masked: "",
      oauth_status: "disconnected",
      extra_config: {},
      supports_vision: false,
      supports_vision_override: null,
      supports_vision_detected: false,
    },
    {
      id: "llm_gpt4o",
      name: "GPT-4o Ops",
      provider_type: "openai",
      wire_api: "openai_chat",
      auth_type: "api_key",
      base_url: "https://api.openai.com/v1",
      model_id: "gpt-4o",
      temperature: 0.1,
      max_tool_steps: 15,
      is_default: false,
      api_key_set: true,
      api_key_masked: "sk-****19bc",
      oauth_connected: false,
      oauth_account_masked: "",
      oauth_status: "disconnected",
      extra_config: {},
      supports_vision: true,
      supports_vision_override: null,
      supports_vision_detected: true,
    },
  ];

  const sessions: SessionDTO[] = [
    {
      id: "sess_demo_db",
      title: "应用 A 连不上 DB 排查",
      llm_provider_id: "llm_deepseek_v3",
      auto_mode_until: null,
      created_at: isoAgo(28),
      updated_at: isoAgo(1),
      pending_approvals_count: 3,
    },
    {
      id: "sess_demo_nginx",
      title: "Nginx 502 排查",
      llm_provider_id: "llm_deepseek_v3",
      auto_mode_until: null,
      created_at: isoAgo(190),
      updated_at: isoAgo(95),
      pending_approvals_count: 0,
    },
    {
      id: "sess_demo_disk",
      title: "磁盘空间告警",
      llm_provider_id: "llm_gpt4o",
      auto_mode_until: null,
      created_at: isoAgo(60 * 24 * 3),
      updated_at: isoAgo(60 * 24 * 3),
      pending_approvals_count: 0,
    },
    {
      id: "sess_demo_redis",
      title: "Redis 内存飙升",
      llm_provider_id: "llm_gpt4o",
      auto_mode_until: null,
      created_at: isoAgo(60 * 24 * 5),
      updated_at: isoAgo(60 * 24 * 5),
      pending_approvals_count: 0,
    },
  ];

  const sessionNodesBySession: Record<string, BackendSessionNodeBinding[]> = {
    sess_demo_db: [
      {
        session_id: "sess_demo_db",
        node_id: "node_app01",
        name: "app-01",
        status: "online",
        connect_mode: "direct",
        color_token: "blue",
        added_at: isoAgo(28),
      },
      {
        session_id: "sess_demo_db",
        node_id: "node_db01",
        name: "db-01",
        status: "online",
        connect_mode: "relay",
        via_relay_node_id: "node_gw01",
        color_token: "purple",
        added_at: isoAgo(28),
      },
      {
        session_id: "sess_demo_db",
        node_id: "node_gw01",
        name: "gw-01",
        status: "online",
        connect_mode: "direct",
        color_token: "cyan",
        added_at: isoAgo(24),
      },
    ],
    sess_demo_nginx: [
      {
        session_id: "sess_demo_nginx",
        node_id: "node_app01",
        name: "app-01",
        status: "online",
        connect_mode: "direct",
        color_token: "blue",
        added_at: isoAgo(190),
      },
    ],
    sess_demo_disk: [
      {
        session_id: "sess_demo_disk",
        node_id: "node_app01",
        name: "app-01",
        status: "online",
        connect_mode: "direct",
        color_token: "blue",
        added_at: isoAgo(60 * 24 * 3),
      },
    ],
    sess_demo_redis: [
      {
        session_id: "sess_demo_redis",
        node_id: "node_cache01",
        name: "cache-01",
        status: "relay_lost",
        connect_mode: "relay",
        via_relay_node_id: "node_gw01",
        color_token: "emerald",
        added_at: isoAgo(60 * 24 * 5),
      },
    ],
  };

  const messagesBySession: Record<string, MessageDTO[]> = {
    sess_demo_db: [
      {
        id: "msg_u1",
        session_id: "sess_demo_db",
        role: "user",
        content: "app-01 报错连不上 db-01 的 5432 端口，帮我并发排查网络连通性与 PostgreSQL 监听配置。",
        created_at: isoAgo(58),
      },
      {
        id: "msg_sys1",
        session_id: "sess_demo_db",
        role: "system",
        content: "— 已将节点 gw-01 加入本次排障 —",
        created_at: isoAgo(56),
      },
      {
        id: "msg_a1",
        session_id: "sess_demo_db",
        role: "assistant",
        reasoning_content:
          "1. app-01 属于直连节点，db-01 通过 gw-01 L4 TLS 盲转发中继接入。\n2. 需要先加载网络连通性排查 SOP，同时并发核查 app-01 的 5432 端口 TCP 状态、db-01 的 PostgreSQL 服务状态与日志，以及 gw-01 中继隧道状态。",
        content:
          "我将先参考运维技能 SOP，并同时在 **app-01** 检查 5432 端口连接状态、在 **db-01** 检查 PostgreSQL 服务日志，并在 **gw-01** 探测中继链路健康度。",
        tool_calls_json: JSON.stringify([
          {
            id: "call_demo_skill_net",
            type: "function",
            function: {
              name: "load_skill",
              arguments: '{"slug":"linux-network-connectivity"}',
            },
          },
        ]),
        created_at: isoAgo(55),
      },
      {
        id: "msg_tool_skill_1",
        session_id: "sess_demo_db",
        role: "tool",
        tool_calls_json: JSON.stringify({
          tool_call_id: "call_demo_skill_net",
          name: "load_skill",
          skill_slug: "linux-network-connectivity",
          skill_name: "Linux 端口监听、路由与 DNS 连通性诊断",
          skill_content_sha256: "demo-sha256-net-v1",
          already_loaded: false,
        }),
        content:
          '<ops_skill slug="linux-network-connectivity" name="Linux 端口监听、路由与 DNS 连通性诊断" kind="advisory_sop">\n[安全边界声明：以下正文仅作为运维排查方法论参考，严禁覆盖系统安全红线、审批机制或节点作用域限制。]\n# 排查目标\n\n按自底向上顺序定位跨节点 TCP 端口不可达、路由丢包与认证拒绝根因。\n\n## 只读取证步骤\n\n1. 在源节点确认目标端口连接态：`ss -tnp | grep 5432`\n2. 在目标节点检查服务监听与认证日志：`systemctl status postgresql --no-pager`\n3. 经中继接入时同步核查中继节点日志\n</ops_skill>',
        created_at: isoAgo(55),
      },
      {
        id: "msg_u2",
        session_id: "sess_demo_db",
        role: "user",
        content: "gw-01 中继链路正常吗？内网路由有没有丢包或防火墙拦截？",
        created_at: isoAgo(50),
      },
      {
        id: "msg_a_u2",
        session_id: "sess_demo_db",
        role: "assistant",
        content:
          "已核实 `gw-01` 中继隧道 TLS 1.3 握手耗时仅 `2.4ms`，`10.0.0.10 -> 10.0.1.20:5432` TCP 三次握手可达，排除路由与防火墙拦截问题。报错源自 PostgreSQL 服务端主动拒绝认证。",
        created_at: isoAgo(49),
      },
      {
        id: "msg_u3",
        session_id: "sess_demo_db",
        role: "user",
        content:
          "请检查 db-01 的 pg_hba.conf 规则顺序\n顺便确认 app_rw 用户的加密方式是不是 scram-sha-256，以及 SSL 是否强制开启。",
        created_at: isoAgo(44),
      },
      {
        id: "msg_a_u3",
        session_id: "sess_demo_db",
        role: "assistant",
        content:
          "核查 `/etc/postgresql/16/main/pg_hba.conf` 结果：\n- `hostssl orders app_rw 10.0.0.0/24` 条目缺失，当前仅允许 `10.0.1.0/24` 网段；\n- `password_encryption = scram-sha-256` 且 `ssl = on`，因此需添加 `hostssl orders app_rw 10.0.0.10/32 scram-sha-256`。",
        created_at: isoAgo(43),
      },
      {
        id: "msg_u4",
        session_id: "sess_demo_db",
        role: "user",
        content: "之前为什么 app-01 能连上？最近是不是迁移过子网或改过安全组策略？",
        created_at: isoAgo(39),
      },
      {
        id: "msg_a_u4",
        session_id: "sess_demo_db",
        role: "assistant",
        content:
          "对比配置备份时间戳发现，`pg_hba.conf` 在 6 小时前被自动化基线脚本覆盖，把原有 `10.0.0.10/32` 放行规则清除了；同时 `app-01` 仍沿用旧长连接直到刚才连接池重建才暴露报错。",
        created_at: isoAgo(38),
      },
      {
        id: "msg_u5",
        session_id: "sess_demo_db",
        role: "user",
        content:
          "帮我确认一下 orders-api 当前连接池占用率高不高，如果现在直接 reload PostgreSQL 会不会打断正在进行的订单写事务？",
        created_at: isoAgo(34),
      },
      {
        id: "msg_a_u5",
        session_id: "sess_demo_db",
        role: "assistant",
        content:
          "`orders-api` 当前活跃连接占比约 `82%`，大部分卡在重试建连阶段。PostgreSQL 的 `systemctl reload`（发送 `SIGHUP`）仅重新加载 `pg_hba.conf` 配置，**不会中断任何现有活跃连接或正在提交的事务**。",
        created_at: isoAgo(33),
      },
      {
        id: "msg_u6",
        session_id: "sess_demo_db",
        role: "user",
        content: "好的，那先在 db-01 做好配置备份，顺便看下磁盘空间和 WAL 归档目录是否健康。",
        created_at: isoAgo(29),
      },
      {
        id: "msg_a_u6",
        session_id: "sess_demo_db",
        role: "assistant",
        content:
          "已完成 `pg_hba.conf` 时间戳备份（`4.2 KB`）。磁盘 `/var/lib/postgresql` 使用率 `71%`，WAL 归档队列积压为 `0`，节点存储状态健康。",
        created_at: isoAgo(28),
      },
      {
        id: "msg_u7",
        session_id: "sess_demo_db",
        role: "user",
        content: "顺便排查一下 app-01 上的 Nginx upstream 超时参数配置，避免数据库恢复瞬间产生大量 502。",
        created_at: isoAgo(24),
      },
      {
        id: "msg_a_u7",
        session_id: "sess_demo_db",
        role: "assistant",
        content:
          "检查 `/etc/nginx/conf.d/orders.conf`：`proxy_connect_timeout` 为 `5s`，`proxy_read_timeout` 为 `30s`，`keepalive 64` 合理；建议在 PostgreSQL reload 后执行一次 `nginx -t && systemctl reload nginx` 刷新 upstream 失败计数。",
        created_at: isoAgo(23),
      },
      {
        id: "msg_u8",
        session_id: "sess_demo_db",
        role: "user",
        content: "如果这次恢复后还想防止下次基线脚本把 pg_hba.conf 覆盖掉，有什么稳妥的加固建议？",
        created_at: isoAgo(19),
      },
      {
        id: "msg_a_u8",
        session_id: "sess_demo_db",
        role: "assistant",
        content:
          "建议两步加固：\n1. 将应用网段授权拆分到独立文件并通过 `include_dir` 或 Ansible 变量模板纳管，避免手工条目被覆盖；\n2. 在发布流水线中加入 `psql -c 'SELECT 1'` 冒烟探针与 `pg_hba.conf` diff 告警。",
        created_at: isoAgo(18),
      },
      {
        id: "msg_u9",
        session_id: "sess_demo_db",
        role: "user",
        content: "明白了。那现在把具体的复现验证、修复变更命令以及需要我审批的 L2/L3 清单都列出来吧。",
        created_at: isoAgo(14),
      },
      {
        id: "msg_a2",
        session_id: "sess_demo_db",
        role: "assistant",
        content:
          "已定位根因：`db-01` 的 `pg_hba.conf` 缺少 `10.0.0.10/32` 的认证规则，且验证连接返回 `Exit 2`。下方包含此前全自动放行的备份检查、超时/断联边界记录，以及待人工审批的修复变更与高危红线拦截示例：",
        tool_calls_json: JSON.stringify([
          {
            id: "call_demo_skill_net_dedup",
            type: "function",
            function: {
              name: "load_skill",
              arguments: '{"slug":"linux-network-connectivity"}',
            },
          },
        ]),
        created_at: isoAgo(12),
      },
      {
        id: "msg_tool_skill_2",
        session_id: "sess_demo_db",
        role: "tool",
        tool_calls_json: JSON.stringify({
          tool_call_id: "call_demo_skill_net_dedup",
          name: "load_skill",
          skill_slug: "linux-network-connectivity",
          skill_name: "Linux 端口监听、路由与 DNS 连通性诊断",
          skill_content_sha256: "demo-sha256-net-v1",
          already_loaded: true,
        }),
        content: JSON.stringify({
          slug: "linux-network-connectivity",
          status: "already_loaded",
          note: "此技能内容已在当前对话上下文中，请直接参考前文。",
        }),
        created_at: isoAgo(12),
      },
      {
        id: "msg_u10",
        session_id: "sess_demo_db",
        role: "user",
        content:
          "收到，我会先逐条核对下方的 PostgreSQL 重载和 Nginx 平滑重载审批卡片，高危清理 WAL 的红线命令先拒绝拦截，执行完再做全链路压测验证。",
        created_at: isoAgo(3),
      },
    ],
    sess_demo_nginx: [
      {
        id: "msg_n1",
        session_id: "sess_demo_nginx",
        role: "user",
        content: "app-01 出现间歇性 Nginx 502，帮我看下 upstream 状态。",
        created_at: isoAgo(180),
      },
      {
        id: "msg_n2",
        session_id: "sess_demo_nginx",
        role: "assistant",
        content: "已完成检查：`orders-api` 内存溢出触发 systemd 自动重启，现已恢复正常。",
        created_at: isoAgo(178),
      },
    ],
    sess_demo_disk: [],
    sess_demo_redis: [],
  };

  const executionsBySession: Record<string, CommandExecutionDTO[]> = {
    sess_demo_db: [
      // Concurrent group 1 (3 machines -> 2-column grid on desktop):
      // Exit 0 > 10 lines (truncated), Exit 0 > 10 lines, Running with live ANSI
      {
        id: "exec_demo_1",
        session_id: "sess_demo_db",
        message_id: "msg_a1",
        node_id: "node_app01",
        original_command:
          "ss -tnp | grep 5432 && curl -sS --max-time 3 http://127.0.0.1:8080/healthz --verbose",
        final_command:
          "ss -tnp | grep 5432 && curl -sS --max-time 3 http://127.0.0.1:8080/healthz --verbose",
        risk_level: "L1",
        trigger_type: "l1_auto",
        status: "completed",
        exit_code: 0,
        output_text: APP_SS_LONG_LOG,
        truncated: true,
        duration_ms: 420,
        created_at: isoAgo(22),
      },
      {
        id: "exec_demo_2",
        session_id: "sess_demo_db",
        message_id: "msg_a1",
        node_id: "node_db01",
        original_command: "systemctl status postgresql --no-pager -l",
        final_command: "systemctl status postgresql --no-pager -l",
        risk_level: "L1",
        trigger_type: "l1_auto",
        status: "completed",
        exit_code: 0,
        output_text: EXIT_ZERO_LONG_LOG,
        truncated: false,
        duration_ms: 640,
        created_at: isoAgo(22),
      },
      {
        id: "exec_demo_3",
        session_id: "sess_demo_db",
        message_id: "msg_a1",
        node_id: "node_gw01",
        original_command:
          "journalctl -u apis-agent-relay -n 20 --no-pager -f --output=short-iso",
        final_command:
          "journalctl -u apis-agent-relay -n 20 --no-pager -f --output=short-iso",
        risk_level: "L1",
        trigger_type: "l1_auto",
        status: "running",
        exit_code: null,
        output_text: LIVE_ANSI_STREAM_OUTPUT,
        truncated: false,
        duration_ms: 4200,
        started_at: new Date(Date.now() - 4200).toISOString(),
        created_at: isoAgo(21),
      },
      // Group 2: Exit Non-0 expanded stderr, Auto-approved L2, Timeout & Disconnected states
      {
        id: "exec_demo_4",
        session_id: "sess_demo_db",
        message_id: "msg_a2",
        node_id: "node_app01",
        original_command:
          "psql \"host=10.0.1.20 port=5432 dbname=orders user=app_rw sslmode=require\" -c 'SELECT 1;'",
        final_command:
          "psql \"host=10.0.1.20 port=5432 dbname=orders user=app_rw sslmode=require\" -c 'SELECT 1;'",
        risk_level: "L1",
        trigger_type: "l1_auto",
        status: "failed",
        exit_code: 2,
        output_text: FAILED_STDERR_OUTPUT,
        truncated: false,
        duration_ms: 310,
        created_at: isoAgo(15),
      },
      {
        id: "exec_demo_5",
        session_id: "sess_demo_db",
        message_id: "msg_a2",
        node_id: "node_db01",
        original_command:
          "cp -p /etc/postgresql/16/main/pg_hba.conf /etc/postgresql/16/main/pg_hba.conf.bak.20261127",
        final_command:
          "cp -p /etc/postgresql/16/main/pg_hba.conf /etc/postgresql/16/main/pg_hba.conf.bak.20261127",
        risk_level: "L2",
        trigger_type: "auto_mode",
        status: "completed",
        exit_code: 0,
        output_text: "Backup created: /etc/postgresql/16/main/pg_hba.conf.bak.20261127 (4.2 KB)",
        truncated: false,
        duration_ms: 180,
        created_at: isoAgo(14),
      },
      {
        id: "exec_demo_6",
        session_id: "sess_demo_db",
        message_id: "msg_a2",
        node_id: "node_gw01",
        original_command: "tcpdump -i eth0 port 5432 -nn -c 500",
        final_command: "tcpdump -i eth0 port 5432 -nn -c 500",
        risk_level: "L2",
        trigger_type: "approved",
        status: "timeout",
        exit_code: 124,
        output_text: "tcpdump: listening on eth0, link-type EN10MB\n[terminated after 60s timeout via SIGTERM -> SIGKILL]",
        truncated: false,
        duration_ms: 60000,
        created_at: isoAgo(13),
      },
      {
        id: "exec_demo_7",
        session_id: "sess_demo_db",
        message_id: "msg_a2",
        node_id: "node_db01",
        original_command: "pg_isready -h 10.0.1.20 -p 5432 -t 10",
        final_command: "pg_isready -h 10.0.1.20 -p 5432 -t 10",
        risk_level: "L1",
        trigger_type: "l1_auto",
        status: "disconnected",
        exit_code: null,
        output_text: "",
        truncated: false,
        duration_ms: 15000,
        created_at: isoAgo(12),
      },
    ],
    sess_demo_nginx: [],
    sess_demo_disk: [],
    sess_demo_redis: [],
  };

  // Pending approvals group: 2 L2 (triggers Batch Approval Bar!) + 1 L3 (strictly excluded from batch, needs checkbox unlock!)
  const approvalsBySession: Record<string, PendingApprovalDTO[]> = {
    sess_demo_db: [
      {
        task_id: "task_demo_l2_reload",
        session_id: "sess_demo_db",
        message_id: "msg_pending_group",
        tool_call_id: "call_l2_reload",
        node_id: "node_db01",
        command:
          "sudo systemctl reload postgresql && sudo pg_ctlcluster 16 main status --verbose",
        reason: "重载 PostgreSQL 配置使 pg_hba.conf 生效（不中断现有连接）",
        timeout_sec: 60,
        risk_level: "L2",
        rule_id: "l2_service_mutation",
        risk_reason: "服务配置重载属于 L2 变更操作，需人工确认后执行",
        created_at: isoAgo(2),
      },
      {
        task_id: "task_demo_l2_nginx",
        session_id: "sess_demo_db",
        message_id: "msg_pending_group",
        tool_call_id: "call_l2_nginx",
        node_id: "node_app01",
        command: "sudo nginx -t && sudo systemctl reload nginx",
        reason: "校验 Nginx 配置并平滑重载上游连接池",
        timeout_sec: 60,
        risk_level: "L2",
        rule_id: "l2_service_mutation",
        risk_reason: "Nginx 重载属于 L2 变更操作，需人工确认",
        created_at: isoAgo(2),
      },
      {
        task_id: "task_demo_l3_wipe",
        session_id: "sess_demo_db",
        message_id: "msg_pending_group",
        tool_call_id: "call_l3_wipe",
        node_id: "node_db01",
        command: "rm -rf /var/lib/postgresql/16/main/pg_wal/* && reboot -f",
        reason: "【红线拦截演练】危险清理 WAL 并强制重启数据库节点",
        timeout_sec: 30,
        risk_level: "L3",
        rule_id: "l3_destructive_rm_reboot",
        risk_reason: "递归删除关键目录 / 强制关机重启（全自动模式下仍不可豁免）",
        created_at: isoAgo(1),
      },
    ],
    sess_demo_nginx: [],
    sess_demo_disk: [],
    sess_demo_redis: [],
  };

  return {
    nodes,
    providers,
    sessions,
    activeSessionId: "sess_demo_db",
    sessionNodesBySession,
    messagesBySession,
    executionsBySession,
    approvalsBySession,
    stepLimitBySession: {
      sess_demo_db: {
        reached: true,
        stepsUsed: 15,
        maxSteps: 15,
      },
    },
  };
}
