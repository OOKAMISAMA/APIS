#!/usr/bin/env python3
"""E3: Interactive/blocking command and process-group SIGTERM->SIGKILL verification.

Verifies:
1. Dispatch `sh -c 'sleep 120 & tail -f /dev/null'` with timeout_sec=10 to node-app01.
2. Confirm mid-execution via `ps aux` that sh, sleep 120, and tail -f are all running.
3. Wait for timeout completion (`command_done`).
4. Immediately run `ps aux` in apis-e2e-node-app01 and verify:
   - sh, sleep 120, tail -f are ALL gone
   - zero zombie (`Z` / `<defunct>`) processes remain
   - SQLite `command_executions` records status='timeout'.
"""

import json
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

CONTAINER = "apis-e2e-node-app01"
CMD = "sh -c 'sleep 120 & tail -f /dev/null'"


def ps_aux():
    return run_cmd(["docker", "exec", CONTAINER, "ps", "aux"]).stdout


def find_leaked_or_zombies(ps_text):
    leaked = []
    zombies = []
    for line in ps_text.splitlines()[1:]:
        parts = line.split(None, 10)
        if len(parts) < 11:
            continue
        stat = parts[7]
        cmdline = parts[10]
        if "ps aux" in cmdline:
            continue
        if "Z" in stat or "defunct" in cmdline:
            zombies.append(line)
        if any(tok in cmdline for tok in ("sleep 120", "tail -f", "sh -c")):
            leaked.append(line)
    return leaked, zombies


def main():
    client = APISClient()
    client.login()

    node = client.get_node_by_name("node-app01")
    node_id = node["id"]
    print(f"[E3] Target node: name={node['name']} id={node_id} status={node['status']}")
    assert node["status"] == "online"

    def responder(idx, req_json):
        if idx == 0:
            return make_tool_call_response("call_e3_pgid", node_id, CMD, "E3 pgid timeout test", timeout_sec=10)
        return make_text_response("E3 timeout observed.")

    mock_llm = MockLLMServer(responder)
    mock_llm.start()
    provider = None
    sse = None

    try:
        provider = client.create_llm_provider("E3-Mock-LLM", mock_llm.base_url)
        sess = client.create_session("E3 Process Group Kill", [node_id], provider["id"])
        sess_id = sess["id"]

        sse = SSESubscriber(client.token, session_id=sess_id)
        sse.start()

        client.post_message(sess_id, "Run blocking process tree with timeout_sec=10")
        ev_start = sse.wait_for("command_start", timeout=20, auto_approve_client=client)
        if not ev_start:
            raise RuntimeError("Did not receive command_start")
        task_id = ev_start["data"]["task_id"]
        t_start = time.time()
        print(f"[E3] command_start task_id={task_id} cmd={ev_start['data'].get('command')}")

        time.sleep(2.0)
        ps_mid = ps_aux()
        print("\n=== [E3] ps aux during execution (t+2s) ===")
        print(ps_mid.strip())

        ev_done = sse.wait_for("command_done", timeout=30)
        if not ev_done:
            raise RuntimeError("Did not receive command_done within 30s")
        t_done = time.time() - t_start
        ps_after = ps_aux()
        print(f"\n[E3] command_done at +{t_done:.2f}s: {json.dumps(ev_done['data'], ensure_ascii=False)}")
        print("\n=== [E3] ps aux immediately after command_done ===")
        print(ps_after.strip())

        sse.wait_for({"run_completed", "run_error"}, timeout=15)

        exec_rows = query_sqlite(
            "SELECT id, final_command, risk_level, trigger_type, status, exit_code, duration_ms, output_text FROM command_executions WHERE id = ?",
            (task_id,),
        )
        print("\n=== [E3] SQLite command_executions ===")
        print(json.dumps(exec_rows, indent=2, ensure_ascii=False))

        mid_has_sleep = "sleep 120" in ps_mid
        mid_has_tail = "tail -f /dev/null" in ps_mid
        leaked, zombies = find_leaked_or_zombies(ps_after)

        ok = True
        if not (mid_has_sleep and mid_has_tail):
            print(f"[E3][FAIL] Mid-execution processes missing! sleep={mid_has_sleep}, tail={mid_has_tail}")
            ok = False
        if not exec_rows or exec_rows[0]["status"] != "timeout":
            print(f"[E3][FAIL] Expected status='timeout', got: {exec_rows}")
            ok = False
        if leaked:
            print(f"[E3][FAIL] Leaked processes after timeout: {leaked}")
            ok = False
        if zombies:
            print(f"[E3][FAIL] Zombie processes after timeout: {zombies}")
            ok = False

        print(f"\n=== [E3] SUMMARY: ok={ok}, elapsed={t_done:.2f}s, leaked={len(leaked)}, zombies={len(zombies)} ===")
        sys.exit(0 if ok else 1)

    finally:
        if sse:
            sse.stop()
        if provider:
            client.delete_llm_provider(provider["id"])
        mock_llm.stop()


if __name__ == "__main__":
    main()
