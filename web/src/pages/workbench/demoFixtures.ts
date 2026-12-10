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
        created_at: isoAgo(27),
      },
      {
        id: "msg_sys1",
        session_id: "sess_demo_db",
        role: "system",
        content: "— 已将节点 gw-01 加入本次排障 —",
        created_at: isoAgo(24),
      },
      {
        id: "msg_a1",
        session_id: "sess_demo_db",
        role: "assistant",
        content:
          "我将同时在 **app-01** 检查 5432 端口连接状态、在 **db-01** 检查 PostgreSQL 服务日志，并在 **gw-01** 探测中继链路健康度。",
        created_at: isoAgo(23),
      },
      {
        id: "msg_a2",
        session_id: "sess_demo_db",
        role: "assistant",
        content:
          "已定位根因：`db-01` 的 `pg_hba.conf` 缺少 `10.0.0.10/32` 的认证规则，且验证连接返回 `Exit 2`。下方包含此前全自动放行的备份检查、超时/断联边界记录，以及待人工审批的修复变更与高危红线拦截示例：",
        created_at: isoAgo(12),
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
