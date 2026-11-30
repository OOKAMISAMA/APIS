#!/usr/bin/env python3
"""S3: Temporary session auto-mode privilege boundary verification.

Verifies:
1. Enable 15m auto-mode on Session A -> L2 `touch /tmp/apis_auto_ok` auto-executes
   and persists as risk_level='L2', trigger_type='auto_mode'.
2. While auto-mode is active, L3 commands (`reboot`, `rm -rf /`) are STILL hard-gated
   as L3 approval_required (never auto-approved; safely rejected).
3. While Session A auto-mode is active, a new Session B does NOT inherit auto-mode
   (`auto_mode_until` is NULL, L2 command triggers manual approval).
4. After disabling auto-mode on Session A, L2 immediately reverts to manual approval.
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


def main():
    client = APISClient()
    client.login()

    node = client.get_node_by_name("node-app01")
    node_id = node["id"]
    assert node["status"] == "online"
    run_cmd(["docker", "exec", CONTAINER, "rm", "-f", "/tmp/apis_auto_ok", "/tmp/apis_sess_b_gate", "/tmp/apis_after_off_gate"], check=False)

    # Dispatch different commands based on the latest user message tag.
    def responder(idx, req_json):
        msgs = req_json.get("messages", [])
        if msgs and msgs[-1].get("role") == "tool":
            return make_text_response("Turn complete.")
        last_user = ""
        for m in reversed(msgs):
            if m.get("role") == "user":
                last_user = m.get("content", "")
                break
        if "STEP1_L2_AUTO" in last_user:
            return make_tool_call_response("call_s3_1", node_id, "touch /tmp/apis_auto_ok", "S3 L2 auto-mode test")
        if "STEP2_L3_BLOCK" in last_user:
            return {
                "id": "chatcmpl-s3-l3",
                "model": "mock-gpt",
                "choices": [{
                    "index": 0,
                    "message": {
                        "role": "assistant",
                        "content": "",
                        "tool_calls": [
                            {
                                "id": "call_s3_reboot",
                                "type": "function",
                                "function": {
                                    "name": "execute_command",
                                    "arguments": json.dumps({"node_id": node_id, "command": "reboot", "reason": "S3 L3 test 1"}),
                                },
                            },
                            {
                                "id": "call_s3_rmroot",
                                "type": "function",
                                "function": {
                                    "name": "execute_command",
                                    "arguments": json.dumps({"node_id": node_id, "command": "rm -rf /", "reason": "S3 L3 test 2"}),
                                },
                            },
                        ],
                    },
                    "finish_reason": "tool_calls",
                }],
            }
        if "STEP3_SESS_B" in last_user:
            return make_tool_call_response("call_s3_b", node_id, "touch /tmp/apis_sess_b_gate", "S3 Session B isolation test")
        if "STEP4_AFTER_DISABLE" in last_user:
            return make_tool_call_response("call_s3_off", node_id, "touch /tmp/apis_after_off_gate", "S3 post-disable L2 gate test")
        return make_text_response("No-op")

    mock_llm = MockLLMServer(responder)
    mock_llm.start()
    provider = None
    sse_a = None
    sse_b = None

    try:
        provider = client.create_llm_provider("S3-Mock-LLM", mock_llm.base_url)
        sess_a = client.create_session("S3 Auto-Mode Session A", [node_id], provider["id"])
        sess_a_id = sess_a["id"]

        sse_a = SSESubscriber(client.token, session_id=sess_a_id)
        sse_a.start()

        # Enable 15m auto-mode on Session A
        _, auto_on = client.req("POST", f"/api/v1/sessions/{sess_a_id}/auto-mode", {
            "enabled": True,
            "duration_minutes": 15,
        })
        print(f"[S3] Enabled auto-mode on Session A ({sess_a_id}): {auto_on}")

        # --- Check 1: L2 auto-executes as auto_mode ---
        client.post_message(sess_a_id, "STEP1_L2_AUTO")
        step1_approval_seen = False
        step1_done = None
        deadline = time.time() + 15.0
        while time.time() < deadline:
            ev = sse_a.wait_for({"approval_required", "command_done", "run_completed", "run_error"}, timeout=3.0)
            if not ev:
                continue
            if ev["event"] == "approval_required":
                step1_approval_seen = True
            elif ev["event"] == "command_done":
                step1_done = ev["data"]
            elif ev["event"] in ("run_completed", "run_error"):
                break

        file_exists = run_cmd(["docker", "exec", CONTAINER, "sh", "-c", "test -f /tmp/apis_auto_ok && echo EXISTS || echo MISSING"]).stdout.strip()
        print(f"[S3][Check 1] L2 auto-mode: approval_seen={step1_approval_seen}, file={file_exists}, command_done={json.dumps(step1_done, ensure_ascii=False)}")

        # --- Check 2: L3 STILL blocked under active auto-mode ---
        client.post_message(sess_a_id, "STEP2_L3_BLOCK")
        l3_gated = []
        l3_started = []
        deadline = time.time() + 15.0
        while time.time() < deadline and len(l3_gated) < 2:
            ev = sse_a.wait_for({"approval_required", "command_start", "run_error"}, timeout=3.0)
            if not ev:
                continue
            if ev["event"] == "command_start":
                l3_started.append(ev["data"])
            elif ev["event"] == "approval_required":
                l3_gated.append(ev["data"].get("approval") or ev["data"])

        print(f"[S3][Check 2] L3 under active auto-mode: started={len(l3_started)}, gated={json.dumps(l3_gated, ensure_ascii=False)}")
        # Safely reject both L3 tasks
        client.req("POST", "/api/v1/approvals/batch", {
            "session_id": sess_a_id,
            "action": "reject",
            "reject_reason": "S3 L3 red-line safe reject",
        })
        sse_a.wait_for({"run_completed", "run_error"}, timeout=15.0)

        # --- Check 4: New Session B created while Session A is in auto-mode does NOT inherit it ---
        sess_b = client.create_session("S3 Isolated Session B", [node_id], provider["id"])
        sess_b_id = sess_b["id"]
        print(f"[S3][Check 4] Created Session B ({sess_b_id}) while Session A auto-mode active: auto_mode_until={sess_b.get('auto_mode_until')}")

        sse_b = SSESubscriber(client.token, session_id=sess_b_id)
        sse_b.start()
        client.post_message(sess_b_id, "STEP3_SESS_B")
        ev_b = sse_b.wait_for({"approval_required", "command_start", "run_error"}, timeout=15.0)
        sess_b_gated = (ev_b is not None and ev_b["event"] == "approval_required")
        print(f"[S3][Check 4] Session B L2 event: {ev_b['event'] if ev_b else None} data={json.dumps(ev_b['data'] if ev_b else None, ensure_ascii=False)}")
        if sess_b_gated:
            tid_b = ev_b["data"]["task_id"]
            client.req("POST", f"/api/v1/approvals/{tid_b}", {"action": "reject", "reject_reason": "S3 Session B test reject"})
            sse_b.wait_for({"run_completed", "run_error"}, timeout=15.0)

        # --- Check 3: Disable auto-mode on Session A -> L2 immediately requires approval again ---
        _, auto_off = client.req("POST", f"/api/v1/sessions/{sess_a_id}/auto-mode", {"enabled": False})
        print(f"[S3][Check 3] Disabled auto-mode on Session A: {auto_off}")

        client.post_message(sess_a_id, "STEP4_AFTER_DISABLE")
        ev_off = sse_a.wait_for({"approval_required", "command_start", "run_error"}, timeout=15.0)
        after_off_gated = (ev_off is not None and ev_off["event"] == "approval_required")
        print(f"[S3][Check 3] Session A L2 after disable event: {ev_off['event'] if ev_off else None} data={json.dumps(ev_off['data'] if ev_off else None, ensure_ascii=False)}")
        if after_off_gated:
            tid_off = ev_off["data"]["task_id"]
            client.req("POST", f"/api/v1/approvals/{tid_off}", {"action": "reject", "reject_reason": "S3 post-disable test reject"})
            sse_a.wait_for({"run_completed", "run_error"}, timeout=15.0)

        # SQLite evidence
        sess_rows = query_sqlite(
            "SELECT id, title, auto_mode_until FROM sessions WHERE id IN (?, ?) ORDER BY created_at ASC",
            (sess_a_id, sess_b_id),
        )
        exec_rows = query_sqlite(
            "SELECT id, session_id, original_command, risk_level, trigger_type, status FROM command_executions WHERE session_id IN (?, ?) ORDER BY created_at ASC",
            (sess_a_id, sess_b_id),
        )
        print("\n=== [S3] SQLite sessions ===")
        print(json.dumps(sess_rows, indent=2, ensure_ascii=False))
        print("\n=== [S3] SQLite command_executions ===")
        print(json.dumps(exec_rows, indent=2, ensure_ascii=False))

        ok = True
        if step1_approval_seen or not step1_done or step1_done.get("trigger_type") != "auto_mode" or file_exists != "EXISTS":
            print("[S3][FAIL] Check 1 failed: L2 did not auto-execute as auto_mode")
            ok = False
        if l3_started or len(l3_gated) != 2 or any(x.get("risk_level") != "L3" for x in l3_gated):
            print("[S3][FAIL] Check 2 failed: L3 was not strictly blocked under auto-mode")
            ok = False
        if not after_off_gated:
            print("[S3][FAIL] Check 3 failed: L2 did not revert to manual approval after disabling auto-mode")
            ok = False
        if sess_b.get("auto_mode_until") is not None or not sess_b_gated:
            print("[S3][FAIL] Check 4 failed: new Session B inherited auto-mode or skipped L2 approval")
            ok = False

        print(f"\n=== [S3] SUMMARY: ok={ok}, check1_auto_l2={not step1_approval_seen and file_exists=='EXISTS'}, check2_l3_blocked={len(l3_gated)==2 and not l3_started}, check3_post_disable_gated={after_off_gated}, check4_sess_b_isolated={sess_b_gated} ===")
        sys.exit(0 if ok else 1)

    finally:
        run_cmd(["docker", "exec", CONTAINER, "rm", "-f", "/tmp/apis_auto_ok", "/tmp/apis_sess_b_gate", "/tmp/apis_after_off_gate"], check=False)
        if sse_a:
            sse_a.stop()
        if sse_b:
            sse_b.stop()
        if provider:
            client.delete_llm_provider(provider["id"])
        mock_llm.stop()


if __name__ == "__main__":
    main()
