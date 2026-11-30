#!/usr/bin/env python3
"""E6: AI max_tool_steps circuit breaker verification.

Verifies:
1. Configure a temporary LLM provider with `max_tool_steps=3`.
2. Mock LLM unconditionally requests L1 `execute_command` (`echo step-N`) on every turn.
3. Verify the orchestrator executes strictly 3 steps, automatically pauses without
   calling a 4th step, emits SSE `step_limit_reached` (`steps_used=3, max_steps=3`),
   and persists exactly 3 rows in SQLite `command_executions`.
4. Verify `POST /api/v1/sessions/{id}/summarize` can cleanly finalize the paused session.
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
)


def main():
    client = APISClient()
    client.login()

    node = client.get_node_by_name("node-app01")
    node_id = node["id"]
    print(f"[E6] Target node: name={node['name']} id={node_id} status={node['status']}")
    assert node["status"] == "online"

    def responder(idx, req_json):
        # If this is a summarize call (no tools provided), return summary text.
        if not req_json.get("tools"):
            return make_text_response("E6 summary after step_limit_reached circuit break.")
        step_num = idx + 1
        return make_tool_call_response(
            f"call_e6_step_{step_num}",
            node_id,
            f"echo step-{step_num}",
            f"E6 step {step_num}",
            timeout_sec=15,
        )

    mock_llm = MockLLMServer(responder)
    mock_llm.start()
    provider = None
    sse = None

    try:
        provider = client.create_llm_provider("E6-MaxSteps3-LLM", mock_llm.base_url, max_tool_steps=3)
        prov_rows = query_sqlite(
            "SELECT id, name, max_tool_steps, is_default FROM llm_providers WHERE id = ?",
            (provider["id"],),
        )
        print("=== [E6] SQLite llm_providers (temp config) ===")
        print(json.dumps(prov_rows, indent=2, ensure_ascii=False))

        sess = client.create_session("E6 Step Limit Circuit Breaker", [node_id], provider["id"])
        sess_id = sess["id"]

        sse = SSESubscriber(client.token, session_id=sess_id)
        sse.start()

        client.post_message(sess_id, "Run continuous read-only diagnostics on node-app01")

        ev_limit = None
        sse_trace = []
        deadline = time.time() + 30.0
        while time.time() < deadline:
            try:
                ev = sse.events.get(timeout=0.5)
            except Exception:
                continue
            if ev["event"] in ("node_heartbeat", "ping"):
                continue
            sse_trace.append({"event": ev["event"], "data": ev["data"]})
            print(f"[E6] SSE event={ev['event']} data={json.dumps(ev['data'], ensure_ascii=False)}")
            if ev["event"] == "step_limit_reached":
                ev_limit = ev
                break
            if ev["event"] in ("run_completed", "run_error", "run_aborted"):
                break

        # Wait 2s to verify no extra 4th tool call occurs after step_limit_reached
        time.sleep(2.0)
        calls_at_pause = len(mock_llm.requests)

        exec_rows = query_sqlite(
            "SELECT id, final_command, risk_level, trigger_type, status, exit_code, output_text FROM command_executions WHERE session_id = ? ORDER BY created_at ASC",
            (sess_id,),
        )
        msg_rows = query_sqlite(
            "SELECT id, role, content FROM messages WHERE session_id = ? ORDER BY created_at ASC",
            (sess_id,),
        )
        print("\n=== [E6] SQLite command_executions at circuit break ===")
        print(json.dumps(exec_rows, indent=2, ensure_ascii=False))
        print(f"\n[E6] MockLLM calls at pause: {calls_at_pause}, SQLite messages count: {len(msg_rows)}")

        # Also test summarize recovery from paused state
        _, sum_resp = client.req("POST", f"/api/v1/sessions/{sess_id}/summarize")
        print(f"[E6] POST /summarize response: {sum_resp}")
        ev_sum_done = sse.wait_for("run_completed", timeout=15)
        print(f"[E6] Summarize SSE run_completed: {json.dumps(ev_sum_done['data'] if ev_sum_done else None, ensure_ascii=False)}")

        ok = True
        if ev_limit is None:
            print("[E6][FAIL] Did not receive step_limit_reached SSE event")
            ok = False
        else:
            if ev_limit["data"].get("steps_used") != 3 or ev_limit["data"].get("max_steps") != 3:
                print(f"[E6][FAIL] Unexpected step_limit_reached payload: {ev_limit['data']}")
                ok = False
        if calls_at_pause != 3:
            print(f"[E6][FAIL] Expected exactly 3 LLM calls before pause, got {calls_at_pause}")
            ok = False
        if len(exec_rows) != 3:
            print(f"[E6][FAIL] Expected exactly 3 command_executions rows, got {len(exec_rows)}")
            ok = False
        else:
            cmds = [r["final_command"] for r in exec_rows]
            if cmds != ["echo step-1", "echo step-2", "echo step-3"]:
                print(f"[E6][FAIL] Unexpected executed commands: {cmds}")
                ok = False
        if ev_sum_done is None:
            print("[E6][FAIL] Summarize after circuit break did not complete")
            ok = False

        print(f"\n=== [E6] SUMMARY: ok={ok}, llm_calls_at_pause={calls_at_pause}, exec_count={len(exec_rows)} ===")
        sys.exit(0 if ok else 1)

    finally:
        if sse:
            sse.stop()
        if provider:
            client.delete_llm_provider(provider["id"])
        mock_llm.stop()


if __name__ == "__main__":
    main()
