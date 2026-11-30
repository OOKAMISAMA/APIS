#!/usr/bin/env python3
"""E1: Mid-execution network disconnect test.

Verifies:
1. Dispatch `sleep 30` to node-app01.
2. After 5s, run `docker network disconnect apis_e2e_net_edge apis-e2e-node-app01`.
3. Observe exact timing and verify after 15s grace period:
   - task is persisted in SQLite `command_executions` as `CONNECTION_LOST`
   - system/tool prompt fed back to LLM warns that execution outcome is unknown
     and forbids blindly retrying non-idempotent operations.
4. Reconnect network and verify node-app01 returns online.
"""

import json
import sys
import time

from t42_lib import (
    APISClient,
    MockLLMServer,
    SSESubscriber,
    docker_logs_since,
    make_text_response,
    make_tool_call_response,
    query_sqlite,
    run_cmd,
    ts_iso,
)

NET_EDGE = "apis_e2e_net_edge"
CONTAINER = "apis-e2e-node-app01"
NODE_IP = "172.28.0.30"


def ensure_network_connected():
    p = run_cmd(["docker", "inspect", CONTAINER, "--format", "{{json .NetworkSettings.Networks}}"], check=False)
    if NET_EDGE not in (p.stdout or ""):
        print(f"[E1] Reconnecting {CONTAINER} to {NET_EDGE} (IP {NODE_IP})...")
        run_cmd(["docker", "network", "connect", "--ip", NODE_IP, NET_EDGE, CONTAINER], check=False)


def main():
    since_iso = ts_iso()
    client = APISClient()
    client.login()

    ensure_network_connected()
    node = client.get_node_by_name("node-app01")
    node_id = node["id"]
    print(f"[E1] Target node: name={node['name']} id={node_id} status={node['status']}")
    assert node["status"] == "online", f"node-app01 not online: {node['status']}"

    def responder(idx, req_json):
        if idx == 0:
            return make_tool_call_response("call_e1_sleep", node_id, "sleep 30", "E1 disconnect test", timeout_sec=60)
        return make_text_response("E1 observed tool response.")

    mock_llm = MockLLMServer(responder)
    mock_llm.start()
    provider = None
    sess = None
    sse = None
    disconnected = False

    try:
        provider = client.create_llm_provider("E1-Mock-LLM", mock_llm.base_url)
        sess = client.create_session("E1 Mid-Exec Disconnect", [node_id], provider["id"])
        sess_id = sess["id"]
        print(f"[E1] Created session={sess_id} provider={provider['id']} mock={mock_llm.base_url}")

        sse = SSESubscriber(client.token, session_id=sess_id)
        sse.start()

        client.post_message(sess_id, "Execute sleep 30 on node-app01")
        ev_start = sse.wait_for("command_start", timeout=20, auto_approve_client=client)
        if not ev_start:
            raise RuntimeError("Did not receive command_start SSE event")
        task_id = ev_start["data"]["task_id"]
        t_start = time.time()
        print(f"[E1] command_start received at t=0.0s: task_id={task_id} cmd={ev_start['data'].get('command')}")

        time.sleep(1.0)
        ps_before = run_cmd(["docker", "exec", CONTAINER, "ps", "aux"]).stdout
        print("[E1] Container ps aux while running (t+1s):\n" + ps_before.strip())

        # Wait until 5s after command_start
        rem = 5.0 - (time.time() - t_start)
        if rem > 0:
            time.sleep(rem)

        t_disc = time.time()
        print(f"[E1] Disconnecting {CONTAINER} from {NET_EDGE} at t={t_disc - t_start:.2f}s...")
        run_cmd(["docker", "network", "disconnect", NET_EDGE, CONTAINER])
        disconnected = True

        # Check at t_disc + 20s (5s past the 15s grace period) AND wait up to 85s total
        checked_at_20s = False
        ev_done = None
        ev_run_done = None
        deadline = t_disc + 85.0
        while time.time() < deadline:
            elapsed = time.time() - t_disc
            if not checked_at_20s and elapsed >= 20.0:
                checked_at_20s = True
                rows_20 = query_sqlite(
                    "SELECT id, status, exit_code, duration_ms FROM command_executions WHERE id = ?",
                    (task_id,),
                )
                node_20 = query_sqlite("SELECT id, name, status FROM nodes WHERE id = ?", (node_id,))
                print(f"[E1] Snapshot at t_disc+{elapsed:.1f}s: command_executions={rows_20} nodes={node_20}")

            try:
                ev = sse.events.get(timeout=0.5)
                ev_t = ev["ts"] - t_disc
                print(f"[E1] SSE +{ev_t:6.2f}s event={ev['event']} data={json.dumps(ev['data'], ensure_ascii=False)}")
                if ev["event"] == "command_done" and ev["data"].get("task_id") == task_id:
                    ev_done = ev
                if ev["event"] in ("run_completed", "run_error", "run_aborted"):
                    ev_run_done = ev
                    break
            except Exception:
                pass

        t_done = (ev_done["ts"] - t_disc) if ev_done else -1.0
        print(f"\n[E1] Elapsed from disconnect to command_done: {t_done:.2f}s")

        # Query SQLite for command_executions and tool message
        exec_rows = query_sqlite(
            "SELECT id, session_id, node_id, final_command, risk_level, trigger_type, status, exit_code, truncated, duration_ms, output_text FROM command_executions WHERE id = ?",
            (task_id,),
        )
        msg_rows = query_sqlite(
            "SELECT id, role, content, tool_calls_json FROM messages WHERE session_id = ? ORDER BY created_at ASC",
            (sess_id,),
        )
        print("\n=== [E1] SQLite command_executions ===")
        print(json.dumps(exec_rows, indent=2, ensure_ascii=False))
        print("\n=== [E1] SQLite messages ===")
        print(json.dumps(msg_rows, indent=2, ensure_ascii=False))

        print("\n=== [E1] Mock LLM Call #2 received messages ===")
        if len(mock_llm.requests) >= 2:
            print(json.dumps(mock_llm.requests[1]["body"]["messages"], indent=2, ensure_ascii=False))
        else:
            print(f"Only {len(mock_llm.requests)} LLM request(s) received!")

        # Reconnect network and wait for node-app01 to recover online
        ensure_network_connected()
        disconnected = False
        t_rec_start = time.time()
        recovered = False
        for _ in range(45):
            n_now = client.get_node_by_name("node-app01")
            if n_now["status"] == "online":
                recovered = True
                print(f"\n[E1] node-app01 recovered online in {time.time() - t_rec_start:.2f}s")
                break
            time.sleep(1.0)
        if not recovered:
            print("\n[E1] WARNING: node-app01 did not return online within 45s")

        print("\n=== [E1] apis-e2e-server logs ===")
        print(docker_logs_since("apis-e2e-server", since_iso, tail=80))
        print("\n=== [E1] apis-e2e-node-app01 logs ===")
        print(docker_logs_since(CONTAINER, since_iso, tail=80))

        # Assertions
        ok = True
        if not exec_rows or exec_rows[0]["status"] != "CONNECTION_LOST":
            print(f"[E1][FAIL] command_executions.status != CONNECTION_LOST: {exec_rows}")
            ok = False
        tool_msgs = [m for m in msg_rows if m["role"] == "tool"]
        tool_content = tool_msgs[-1]["content"] if tool_msgs else ""
        if "CONNECTION_LOST" not in tool_content or "非幂等" not in tool_content:
            print(f"[E1][FAIL] tool message missing CONNECTION_LOST / non-idempotent warning: {tool_content!r}")
            ok = False
        if len(mock_llm.requests) < 2:
            print("[E1][FAIL] LLM did not receive follow-up turn with CONNECTION_LOST prompt")
            ok = False
        else:
            llm_tool_msgs = [m for m in mock_llm.requests[1]["body"]["messages"] if m.get("role") == "tool"]
            if not llm_tool_msgs or "非幂等" not in llm_tool_msgs[-1].get("content", ""):
                print(f"[E1][FAIL] LLM call #2 missing non-idempotent warning: {llm_tool_msgs}")
                ok = False
        if not recovered:
            print("[E1][FAIL] node-app01 failed to recover online after network reconnect")
            ok = False

        print(f"\n=== [E1] SUMMARY: ok={ok}, disconnect_to_connection_lost_sec={t_done:.2f}s ===")
        sys.exit(0 if ok else 1)

    finally:
        if disconnected:
            ensure_network_connected()
        if sse:
            sse.stop()
        if provider:
            client.delete_llm_provider(provider["id"])
        mock_llm.stop()


if __name__ == "__main__":
    main()
