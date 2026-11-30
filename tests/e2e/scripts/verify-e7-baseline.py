#!/usr/bin/env python3
"""E7: Non-functional baseline verification.

Verifies:
1. Idle resource footprint via `docker stats --no-stream`:
   - Standalone agent containers (`apis-e2e-node-app01`, `apis-e2e-node-gw01`) idle Mem < 20 MiB and CPU < 1%.
   - Also reports `apis-agent` process RSS inside `apis-e2e-node-db01` (which co-hosts PostgreSQL 16).
2. 5 consecutive online `echo ok` commands on `node-app01`:
   - Measures dispatch-to-stream and dispatch-to-done latency from server SSE RFC3339Nano timestamps
     (strict upper bounds on dispatch-to-execution-start latency) and verifies all 5 < 300ms.
"""

import datetime
import json
import re
import sys
import time

from t42_lib import (
    APISClient,
    MockLLMServer,
    SSESubscriber,
    make_text_response,
    make_tool_call_response,
    query_sqlite,
    run_cmd,
)

AGENT_CONTAINERS = ["apis-e2e-node-app01", "apis-e2e-node-gw01"]
ALL_CONTAINERS = [
    "apis-e2e-server",
    "apis-e2e-tls-proxy",
    "apis-e2e-node-app01",
    "apis-e2e-node-gw01",
    "apis-e2e-node-db01",
]


def parse_rfc3339_ns(ts_str):
    # Python 3.11+ fromisoformat handles fractional seconds, normalize trailing Z and trim >6 digits
    s = ts_str.rstrip("Z")
    if "." in s:
        head, frac = s.split(".", 1)
        frac_ns = int((frac + "000000000")[:9])
        dt = datetime.datetime.fromisoformat(head).replace(tzinfo=datetime.timezone.utc)
        return int(dt.timestamp()) * 1_000_000_000 + frac_ns
    dt = datetime.datetime.fromisoformat(s).replace(tzinfo=datetime.timezone.utc)
    return int(dt.timestamp()) * 1_000_000_000


def parse_mem_mib(mem_usage_str):
    first = mem_usage_str.split("/")[0].strip()
    m = re.match(r"^([0-9.]+)\s*([KMG]i?B|B)$", first)
    if not m:
        raise ValueError(f"Unrecognized memory unit: {mem_usage_str!r}")
    val = float(m.group(1))
    unit = m.group(2)
    if unit == "B":
        return val / (1024 * 1024)
    if unit in ("KiB", "KB"):
        return val / 1024.0
    if unit in ("MiB", "MB"):
        return val
    if unit in ("GiB", "GB"):
        return val * 1024.0
    raise ValueError(f"Unhandled memory unit: {unit}")


def parse_cpu_pct(cpu_str):
    return float(cpu_str.strip().rstrip("%"))


def main():
    client = APISClient()
    client.login()

    # Wait 3s for idle steady state
    time.sleep(3.0)

    # 1. Collect docker stats --no-stream
    raw_stats = run_cmd([
        "docker", "stats", "--no-stream",
        "--format", "table {{.Name}}\t{{.CPUPerc}}\t{{.MemUsage}}\t{{.MemPerc}}\t{{.NetIO}}\t{{.PIDs}}",
    ] + ALL_CONTAINERS).stdout
    print("=== [E7] docker stats --no-stream (idle) ===")
    print(raw_stats.strip())

    json_stats = run_cmd([
        "docker", "stats", "--no-stream", "--format", "{{json .}}",
    ] + ALL_CONTAINERS).stdout.strip().splitlines()
    stats_by_name = {}
    for line in json_stats:
        obj = json.loads(line)
        stats_by_name[obj["Name"]] = obj

    # Also sample apis-agent process RSS inside node-db01 (which runs postgres too)
    db_agent_ps = run_cmd([
        "docker", "exec", "apis-e2e-node-db01", "sh", "-c",
        "ps -eo pid,pcpu,rss,comm,args | grep '[a]pis-agent'",
    ]).stdout.strip()
    print(f"\n=== [E7] apis-agent process inside apis-e2e-node-db01 ===\n{db_agent_ps}")

    ok = True
    for cname in AGENT_CONTAINERS:
        st = stats_by_name[cname]
        mem_mb = parse_mem_mib(st["MemUsage"])
        cpu_pct = parse_cpu_pct(st["CPUPerc"])
        print(f"[E7] {cname}: idle_mem={mem_mb:.2f} MiB (<20 MiB), idle_cpu={cpu_pct:.2f}% (<1%)")
        if mem_mb >= 20.0:
            print(f"[E7][FAIL] {cname} idle memory {mem_mb:.2f} MiB >= 20 MiB")
            ok = False
        if cpu_pct >= 1.0:
            print(f"[E7][FAIL] {cname} idle CPU {cpu_pct:.2f}% >= 1%")
            ok = False

    # 2. Measure 5 online `echo ok` dispatches on node-app01
    node = client.get_node_by_name("node-app01")
    node_id = node["id"]
    assert node["status"] == "online"

    def responder(idx, req_json):
        # Single tool call per turn: `echo ok`
        tool_msgs = [m for m in req_json.get("messages", []) if m.get("role") == "tool"]
        user_msgs = [m for m in req_json.get("messages", []) if m.get("role") == "user"]
        if len(tool_msgs) < len(user_msgs):
            n = len(user_msgs)
            return make_tool_call_response(f"call_e7_echo_{n}", node_id, "echo ok", f"E7 latency probe #{n}", timeout_sec=15)
        return make_text_response("ok")

    mock_llm = MockLLMServer(responder)
    mock_llm.start()
    provider = None
    sse = None
    latencies = []

    try:
        provider = client.create_llm_provider("E7-Mock-LLM", mock_llm.base_url)
        sess = client.create_session("E7 Latency Baseline", [node_id], provider["id"])
        sess_id = sess["id"]

        sse = SSESubscriber(client.token, session_id=sess_id)
        sse.start()

        for i in range(1, 6):
            client.post_message(sess_id, f"Probe {i}: run echo ok")
            t_start_ns = None
            t_stream_ns = None
            t_done_ns = None
            task_id = None
            agent_dur_ms = None

            deadline = time.time() + 15.0
            while time.time() < deadline:
                ev = sse.wait_for({"command_start", "command_stream", "command_done", "run_completed", "run_error"}, timeout=5.0)
                if not ev:
                    break
                etype = ev["event"]
                edata = ev["data"]
                if etype == "command_start":
                    task_id = edata.get("task_id")
                    t_start_ns = parse_rfc3339_ns(edata["timestamp"])
                elif etype == "command_stream" and t_stream_ns is None:
                    t_stream_ns = parse_rfc3339_ns(edata["timestamp"])
                elif etype == "command_done":
                    t_done_ns = parse_rfc3339_ns(edata["timestamp"])
                    agent_dur_ms = edata.get("duration_ms")
                elif etype in ("run_completed", "run_error"):
                    break

            if t_start_ns is None or t_done_ns is None:
                raise RuntimeError(f"Probe #{i} missing command_start or command_done")

            dispatch_to_stream_ms = ((t_stream_ns - t_start_ns) / 1e6) if t_stream_ns else None
            dispatch_to_done_ms = (t_done_ns - t_start_ns) / 1e6
            est_start_latency_ms = max(0.0, dispatch_to_done_ms - (agent_dur_ms or 0))
            rec = {
                "run": i,
                "task_id": task_id,
                "dispatch_to_stream_ms": round(dispatch_to_stream_ms, 2) if dispatch_to_stream_ms is not None else None,
                "dispatch_to_done_ms": round(dispatch_to_done_ms, 2),
                "agent_duration_ms": agent_dur_ms,
                "est_dispatch_to_exec_start_upper_bound_ms": round(est_start_latency_ms, 2),
            }
            latencies.append(rec)
            if dispatch_to_done_ms >= 300.0:
                print(f"[E7][FAIL] Run #{i} latency >= 300ms: {rec}")
                ok = False

        exec_rows = query_sqlite(
            "SELECT id, final_command, risk_level, trigger_type, status, exit_code, duration_ms, output_text FROM command_executions WHERE session_id = ? ORDER BY created_at ASC",
            (sess_id,),
        )
        print("\n=== [E7] 5x Online `echo ok` Latency Measurements ===")
        print(json.dumps(latencies, indent=2, ensure_ascii=False))
        avg_done = sum(x["dispatch_to_done_ms"] for x in latencies) / len(latencies)
        max_done = max(x["dispatch_to_done_ms"] for x in latencies)
        avg_start_ub = sum(x["est_dispatch_to_exec_start_upper_bound_ms"] for x in latencies) / len(latencies)
        max_start_ub = max(x["est_dispatch_to_exec_start_upper_bound_ms"] for x in latencies)
        print(f"[E7] Dispatch->Done  avg={avg_done:.2f}ms, max={max_done:.2f}ms (all < 300ms)")
        print(f"[E7] Dispatch->Start upper-bound avg={avg_start_ub:.2f}ms, max={max_start_ub:.2f}ms (all < 300ms)")

        print("\n=== [E7] SQLite command_executions (5 probes) ===")
        print(json.dumps(exec_rows, indent=2, ensure_ascii=False))

        if len(exec_rows) != 5 or any(r["status"] != "completed" or r["output_text"].strip() != "ok" for r in exec_rows):
            print("[E7][FAIL] One or more echo ok probes failed in SQLite")
            ok = False

        print(f"\n=== [E7] SUMMARY: ok={ok}, max_dispatch_to_done_ms={max_done:.2f}, max_start_ub_ms={max_start_ub:.2f} ===")
        sys.exit(0 if ok else 1)

    finally:
        if sse:
            sse.stop()
        if provider:
            client.delete_llm_provider(provider["id"])
        mock_llm.stop()


if __name__ == "__main__":
    main()
