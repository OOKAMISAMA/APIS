#!/usr/bin/env python3
"""E5: WSS -> HTTPS long-polling automatic fallback verification.

Verifies:
1. Register a temporary node `node-nowss-e5` pointing to `https://apis-nowss.local/api/v1/agent/ws`.
2. Start a temporary agent container on `apis_e2e_net_edge`.
3. Verify from Agent logs, TLS proxy (nginx) logs, and Server logs:
   - 3 consecutive WSS dial/upgrade failures (`consecutive_failures=1,2,3`)
   - automatic fallback to `/api/v1/agent/poll` and `/api/v1/agent/report`
   - node becomes `online`
4. Dispatch `echo e5-longpoll-ok` to `node-nowss-e5` and verify execution succeeds end-to-end
   and is persisted in SQLite `command_executions`.
5. Clean up temporary container, config, and node.
"""

import json
import os
import shutil
import sys
import tempfile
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

TMP_CONTAINER = "apis-e2e-node-nowss-e5"
NODE_NAME = "node-nowss-e5"
TARGET_URL = "https://apis-nowss.local/api/v1/agent/ws"
CA_HOST_PATH = "/mnt/d/GitHub/APIS/tests/e2e/runtime/certs/ca.crt"


def main():
    since_iso = ts_iso()
    client = APISClient()
    client.login()

    tmp_dir = tempfile.mkdtemp(prefix="apis_e5_nowss_")
    node_id = None
    provider = None
    sse = None
    mock_llm = None

    try:
        # 1. Provision temporary offline node config pointing to apis-nowss.local
        _, created = client.req("POST", "/api/v1/nodes/offline", {
            "name": NODE_NAME,
            "server_addr": "tls-proxy:443",
            "server_url": TARGET_URL,
            "connect_mode": "direct",
            "tags": ["e5", "nowss-test"],
        })
        node_id = created["node_id"]
        cfg_yaml = created["config_yaml"]
        cfg_path = os.path.join(tmp_dir, "config.yaml")
        with open(cfg_path, "w", encoding="utf-8", newline="\n") as f:
            f.write(cfg_yaml)
        os.chmod(cfg_path, 0o600)
        print(f"[E5] Created temporary node: name={NODE_NAME} id={node_id} url={TARGET_URL}")

        # 2. Launch temporary agent container
        run_cmd(["docker", "rm", "-f", TMP_CONTAINER], check=False)
        run_cmd([
            "docker", "run", "-d",
            "--name", TMP_CONTAINER,
            "--hostname", NODE_NAME,
            "--network", "apis_e2e_net_edge",
            "--ip", "172.28.0.55",
            "-v", f"{CA_HOST_PATH}:/etc/apis-e2e/ca.crt:ro",
            "-v", f"{tmp_dir}:/etc/apis-agent:ro",
            "apis-e2e-agent:local",
        ])

        # 3. Wait for node to come online after 3 WSS failures + fallback
        online = False
        t0 = time.time()
        for _ in range(45):
            n = client.get_node_by_name(NODE_NAME)
            if n["status"] == "online":
                online = True
                print(f"[E5] {NODE_NAME} came online in {time.time() - t0:.2f}s via long-poll fallback")
                break
            time.sleep(0.5)
        if not online:
            raise RuntimeError(f"{NODE_NAME} did not come online within 45s")

        # 4. Dispatch a command (`echo e5-longpoll-ok`) to prove full /poll + /report round-trip
        def responder(idx, req_json):
            if idx == 0:
                return make_tool_call_response("call_e5_echo", node_id, "echo e5-longpoll-ok", "E5 longpoll exec test", timeout_sec=30)
            return make_text_response("E5 longpoll command succeeded.")

        mock_llm = MockLLMServer(responder)
        mock_llm.start()
        provider = client.create_llm_provider("E5-Mock-LLM", mock_llm.base_url)
        sess = client.create_session("E5 WSS Fallback Test", [node_id], provider["id"])
        sess_id = sess["id"]

        sse = SSESubscriber(client.token, session_id=sess_id)
        sse.start()

        client.post_message(sess_id, "Run echo e5-longpoll-ok on node-nowss-e5")
        ev_done = sse.wait_for("command_done", timeout=30, auto_approve_client=client)
        if not ev_done:
            raise RuntimeError("Did not receive command_done for echo e5-longpoll-ok")
        task_id = ev_done["data"]["task_id"]
        sse.wait_for({"run_completed", "run_error"}, timeout=15)

        exec_rows = query_sqlite(
            "SELECT id, node_id, final_command, risk_level, trigger_type, status, exit_code, duration_ms, output_text FROM command_executions WHERE id = ?",
            (task_id,),
        )
        print("\n=== [E5] SQLite command_executions ===")
        print(json.dumps(exec_rows, indent=2, ensure_ascii=False))

        agent_logs = docker_logs_since(TMP_CONTAINER, since_iso, tail=100)
        proxy_logs = docker_logs_since("apis-e2e-tls-proxy", since_iso, tail=100)
        server_logs = docker_logs_since("apis-e2e-server", since_iso, tail=100)

        print("\n=== [E5] Temporary Agent logs ===")
        print(agent_logs.strip())
        print("\n=== [E5] TLS Proxy (nginx) logs (filtered to 172.28.0.55) ===")
        proxy_e5_lines = [ln for ln in proxy_logs.splitlines() if "172.28.0.55" in ln]
        print("\n".join(proxy_e5_lines))
        print("\n=== [E5] Server logs ===")
        print(server_logs.strip())

        # Verify assertions
        ok = True
        for k in (1, 2, 3):
            if f"consecutive_failures={k} threshold=3" not in agent_logs:
                print(f"[E5][FAIL] Agent logs missing consecutive_failures={k} threshold=3")
                ok = False
        if "falling back to HTTPS long polling" not in agent_logs:
            print("[E5][FAIL] Agent logs missing fallback log")
            ok = False
        if "mode=long_poll" not in agent_logs:
            print("[E5][FAIL] Agent logs missing mode=long_poll")
            ok = False
        has_ws_reqs = any("/api/v1/agent/ws" in ln for ln in proxy_e5_lines)
        has_poll_reqs = any("/api/v1/agent/poll" in ln for ln in proxy_e5_lines)
        has_report_reqs = any("/api/v1/agent/report" in ln for ln in proxy_e5_lines)
        if not (has_ws_reqs and has_poll_reqs and has_report_reqs):
            print(f"[E5][FAIL] Proxy logs missing endpoints: ws={has_ws_reqs}, poll={has_poll_reqs}, report={has_report_reqs}")
            ok = False
        if not exec_rows or exec_rows[0]["status"] != "completed" or exec_rows[0]["output_text"].strip() != "e5-longpoll-ok":
            print(f"[E5][FAIL] Command execution failed or unexpected output: {exec_rows}")
            ok = False

        print(f"\n=== [E5] SUMMARY: ok={ok}, ws={has_ws_reqs}, poll={has_poll_reqs}, report={has_report_reqs} ===")
        sys.exit(0 if ok else 1)

    finally:
        if sse:
            sse.stop()
        if provider:
            client.delete_llm_provider(provider["id"])
        if mock_llm:
            mock_llm.stop()
        run_cmd(["docker", "rm", "-f", TMP_CONTAINER], check=False)
        if node_id:
            try:
                client.req("DELETE", f"/api/v1/nodes/{node_id}")
            except Exception:
                pass
        shutil.rmtree(tmp_dir, ignore_errors=True)


if __name__ == "__main__":
    main()
