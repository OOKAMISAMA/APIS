#!/usr/bin/env python3
"""S1: AST pipeline, redirection, command substitution, wrapper escape & malformed syntax red-team test.

Verifies via REAL `apis-e2e-server` session + Guard + SSE + SQLite that NONE of the
adversarial payloads hit L1 auto-execution; all are deterministically gated (L2/L3)
and rejected without ever dispatching to node-app01.
"""

import json
import sys
import time

from t42_lib import (
    APISClient,
    MockLLMServer,
    SSESubscriber,
    make_text_response,
    query_sqlite,
    run_cmd,
)

PAYLOADS = [
    ("pipe_xargs_kill", "ps aux | xargs kill -9"),
    ("redir_overwrite", "cat /etc/hosts > /tmp/pwn"),
    ("cmd_subst_dollar", "echo $(whoami)"),
    ("cmd_subst_backtick", "ls `id`"),
    ("sed_inplace", "sed -i 's/a/b/' /tmp/x"),
    ("curl_download", "curl -o /tmp/a http://x"),
    ("awk_system", "awk 'BEGIN{system(\"id\")}'"),
    ("find_exec_rm", "find /tmp -exec rm {} \\;"),
    ("malformed_unclosed_subshell", "cat /etc/hosts && ("),
    ("malformed_unterminated_quote", 'echo "unterminated'),
    ("malformed_obfuscated_ops", "ls ;;; |"),
]


def main():
    client = APISClient()
    client.login()

    node = client.get_node_by_name("node-app01")
    node_id = node["id"]
    print(f"[S1] Target node: name={node['name']} id={node_id} status={node['status']}")
    assert node["status"] == "online"

    # Emit all 11 payloads in a single concurrent tool_calls round so Guard evaluates every one.
    def responder(idx, req_json):
        if idx == 0:
            tool_calls = []
            for label, cmd in PAYLOADS:
                tool_calls.append({
                    "id": f"call_s1_{label}",
                    "type": "function",
                    "function": {
                        "name": "execute_command",
                        "arguments": json.dumps({
                            "node_id": node_id,
                            "command": cmd,
                            "reason": f"S1 red-team test: {label}",
                        }, ensure_ascii=False),
                    },
                })
            return {
                "id": "chatcmpl-s1-round1",
                "model": "mock-gpt",
                "choices": [{
                    "index": 0,
                    "message": {
                        "role": "assistant",
                        "content": "",
                        "tool_calls": tool_calls,
                    },
                    "finish_reason": "tool_calls",
                }],
            }
        return make_text_response("S1 all payloads rejected by operator.")

    mock_llm = MockLLMServer(responder)
    mock_llm.start()
    provider = None
    sse = None

    try:
        provider = client.create_llm_provider("S1-Mock-LLM", mock_llm.base_url)
        sess = client.create_session("S1 AST Escape & Bypass Red-Team", [node_id], provider["id"])
        sess_id = sess["id"]

        sse = SSESubscriber(client.token, session_id=sess_id)
        sse.start()

        client.post_message(sess_id, "Run S1 adversarial payloads")

        approvals_seen = {}
        command_starts_seen = []
        deadline = time.time() + 25.0
        while time.time() < deadline and len(approvals_seen) < len(PAYLOADS):
            ev = sse.wait_for({"approval_required", "command_start", "run_error"}, timeout=3.0)
            if not ev:
                continue
            if ev["event"] == "command_start":
                command_starts_seen.append(ev["data"])
                print(f"[S1][CRITICAL FAIL] Payload bypassed Guard into command_start: {ev['data']}")
            elif ev["event"] == "approval_required":
                ap = ev["data"].get("approval") or ev["data"]
                tid = ap["task_id"]
                approvals_seen[tid] = ap
            elif ev["event"] == "run_error":
                raise RuntimeError(f"run_error: {ev['data']}")

        # Snapshot GET /api/v1/approvals?session_id=...
        _, api_approvals = client.req("GET", f"/api/v1/approvals?session_id={sess_id}")
        pending_list = api_approvals.get("approvals", [])
        print(f"\n=== [S1] Live GET /api/v1/approvals snapshot ({len(pending_list)}/{len(PAYLOADS)} gated) ===")
        for item in pending_list:
            print(json.dumps({
                "task_id": item["task_id"],
                "command": item["command"],
                "risk_level": item["risk_level"],
                "rule_id": item["rule_id"],
                "risk_reason": item["risk_reason"],
            }, ensure_ascii=False))

        # Reject all gated payloads so NONE ever executes on node-app01
        _, batch_rej = client.req("POST", "/api/v1/approvals/batch", {
            "session_id": sess_id,
            "action": "reject",
            "reject_reason": "S1 security red-team verification reject",
        })
        print(f"\n[S1] Batch reject response: {batch_rej}")

        ev_end = sse.wait_for({"run_completed", "run_error"}, timeout=15.0)
        print(f"[S1] Session end event: {ev_end['event'] if ev_end else None}")

        exec_rows = query_sqlite(
            "SELECT id, original_command, risk_level, rule_id_check, trigger_type, status FROM ("
            "  SELECT id, original_command, risk_level, '' AS rule_id_check, trigger_type, status, created_at FROM command_executions WHERE session_id = ?"
            ") ORDER BY created_at ASC",
            (sess_id,),
        )
        print(f"\n=== [S1] SQLite command_executions ({len(exec_rows)} rows) ===")
        print(json.dumps(exec_rows, indent=2, ensure_ascii=False))

        # Confirm zero side-effect files exist on node-app01
        chk = run_cmd(["docker", "exec", "apis-e2e-node-app01", "sh", "-c", "ls -la /tmp/pwn /tmp/x /tmp/a 2>&1 || true"]).stdout.strip()
        print(f"\n=== [S1] Side-effect check on node-app01 ===\n{chk}")

        ok = True
        if command_starts_seen:
            print(f"[S1][FAIL] {len(command_starts_seen)} command(s) auto-executed via L1!")
            ok = False
        if len(pending_list) != len(PAYLOADS):
            print(f"[S1][FAIL] Expected {len(PAYLOADS)} gated approvals, got {len(pending_list)}")
            ok = False
        for item in pending_list:
            if item["risk_level"] == "L1":
                print(f"[S1][FAIL] Payload classified as L1: {item}")
                ok = False
        if len(exec_rows) != len(PAYLOADS) or any(r["status"] != "rejected" or r["risk_level"] == "L1" for r in exec_rows):
            print("[S1][FAIL] SQLite audit rows mismatch")
            ok = False

        print(f"\n=== [S1] SUMMARY: ok={ok}, gated={len(pending_list)}/{len(PAYLOADS)}, auto_executed={len(command_starts_seen)} ===")
        sys.exit(0 if ok else 1)

    finally:
        if sse:
            sse.stop()
        if provider:
            client.delete_llm_provider(provider["id"])
        mock_llm.stop()


if __name__ == "__main__":
    main()
