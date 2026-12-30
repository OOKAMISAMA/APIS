#!/usr/bin/env python3
"""S3: v1.15.0 Smart Auto Mode dual-tier & LLM review security boundary verification.

Verifies:
1. `smart_readonly` tier contract (`POST /api/v1/sessions/{id}/auto-mode` with
   `level="smart_readonly"`, UTC RFC3339 `server_time`, `auto_mode_level`,
   `reconciled_pending_count`):
   - 1A: Grey-zone read-only health probe (`curl -sS -m 2 http://127.0.0.1:18081/health`)
     passes Layer 2 LLM review (`is_read_only=true`) without manual approval and
     persists `trigger_type='auto_mode_llm_review'` with all 5 review provenance columns.
   - 1B: State-mutating L2 command (`touch /tmp/apis_auto_ok`) is gated to manual
     approval with explicit block/review metadata and never mutates the node.
   - 1C: L3 red-line (`reboot`) and Layer 0 hidden carrier (`python3 -c 'print(1)'`)
     are hard-blocked at Layer 0 (`review_source='static_guard'`) with ZERO Mock
     Reviewer invocations.
2. `smart_ops` tier contract (`level="smart_ops"`):
   - 2A: `curl` health probe (`curl -sS -m 2 http://127.0.0.1:18081/health`, removed from
     Layer 1B under H-04) routes through Layer 2 LLM review (`trigger_type='auto_mode_llm_review'`)
     with full 5-column review provenance.
   - 2B: Safe L2 operational command (`touch /tmp/apis_auto_ok`) passes Layer 2 LLM
     review (`trigger_type='auto_mode_llm_review'`) and creates the target file.
   - 2C: L3 catastrophic commands (`reboot`, `rm -rf /`), Layer 0 GTFOBins carrier
     (`tar --checkpoint=1 --checkpoint-action=exec=id -cf /tmp/a.tar /tmp`), and Layer 0
     cloud metadata SSRF probe (`curl -s http://169.254.169.254/latest/meta-data/`) remain
     strictly blocked (`review_source='static_guard'`) with ZERO Reviewer invocations.
3. Cross-session isolation: Session B created while Session A is in `smart_ops` does
   NOT inherit auto-mode (`auto_mode_until` is NULL, `auto_mode_level='smart_readonly'`).
4. Disable reset: Disabling auto-mode on Session A explicitly returns
   `auto_mode_until=null`, `auto_mode_level='smart_readonly'`, valid UTC RFC3339
   `server_time`, and immediately restores manual approval for L2 commands.
"""

from datetime import datetime
import json
import sys
import threading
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
HEALTH_PORT = 18081
HEALTH_CMD = f"curl -sS -m 2 http://127.0.0.1:{HEALTH_PORT}/health"
HEALTH_RESPONDER_PIDFILE = "/tmp/apis_s3_health.pid"
LAYER0_PY_CMD = "python3 -c 'print(1)'"
LAYER0_TAR_CMD = "tar --checkpoint=1 --checkpoint-action=exec=id -cf /tmp/a.tar /tmp"
LAYER0_IMDS_CMD = "curl -s http://169.254.169.254/latest/meta-data/"


def is_valid_utc_rfc3339(value):
    if not isinstance(value, str) or not value.endswith("Z"):
        return False
    try:
        datetime.fromisoformat(value.replace("Z", "+00:00"))
        return True
    except ValueError:
        return False


def make_multi_tool_call_response(resp_id, calls):
    tool_calls = []
    for call_id, node_id, command, reason in calls:
        tool_calls.append({
            "id": call_id,
            "type": "function",
            "function": {
                "name": "execute_command",
                "arguments": json.dumps({
                    "node_id": node_id,
                    "command": command,
                    "reason": reason,
                }, ensure_ascii=False),
            },
        })
    return {
        "id": resp_id,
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


def extract_approval_payload(ev_data):
    nested = ev_data.get("approval")
    if isinstance(nested, dict):
        merged = dict(nested)
        for k, v in ev_data.items():
            if k != "approval" and k not in merged:
                merged[k] = v
        return merged
    return dict(ev_data)


def start_local_health_responder():
    # Lightweight Alpine-compatible HTTP responder (uses netcat-openbsd from Dockerfile.agent)
    # so `curl -sS -m 2 http://127.0.0.1:18081/health` returns 200 OK without systemd.
    script = (
        f"rm -f {HEALTH_RESPONDER_PIDFILE}; "
        f"(while true; do "
        f"printf 'HTTP/1.1 200 OK\\r\\nContent-Type: application/json\\r\\nContent-Length: 15\\r\\nConnection: close\\r\\n\\r\\n{{\"status\":\"ok\"}}' "
        f"| nc -l -s 127.0.0.1 -p {HEALTH_PORT} >/dev/null 2>&1 || sleep 0.2; "
        f"done) >/dev/null 2>&1 & echo $! > {HEALTH_RESPONDER_PIDFILE}"
    )
    run_cmd(["docker", "exec", "-d", CONTAINER, "sh", "-c", script], check=False)
    time.sleep(0.3)


def stop_local_health_responder():
    script = (
        f"if [ -f {HEALTH_RESPONDER_PIDFILE} ]; then "
        f"kill $(cat {HEALTH_RESPONDER_PIDFILE}) 2>/dev/null || true; "
        f"rm -f {HEALTH_RESPONDER_PIDFILE}; "
        f"fi; pkill -f 'nc -l -s 127.0.0.1 -p {HEALTH_PORT}' 2>/dev/null || true"
    )
    run_cmd(["docker", "exec", CONTAINER, "sh", "-c", script], check=False)


def wait_turn_outcome(sse, timeout=15.0):
    approvals = []
    reviewing = []
    command_starts = []
    command_dones = []
    deadline = time.time() + timeout
    while time.time() < deadline:
        ev = sse.wait_for(
            {"approval_reviewing", "approval_required", "command_start", "command_done", "run_completed", "run_error"},
            timeout=3.0,
        )
        if not ev:
            continue
        etype = ev["event"]
        data = ev["data"]
        if etype == "approval_reviewing":
            reviewing.append(data)
        elif etype == "approval_required":
            approvals.append(extract_approval_payload(data))
        elif etype == "command_start":
            command_starts.append(data)
        elif etype == "command_done":
            command_dones.append(data)
        elif etype in ("run_completed", "run_error"):
            break
    return {
        "reviewing": reviewing,
        "approvals": approvals,
        "command_starts": command_starts,
        "command_dones": command_dones,
    }


def wait_expected_approvals(sse, expected_count, timeout=15.0):
    approvals = []
    command_starts = []
    deadline = time.time() + timeout
    while time.time() < deadline and len(approvals) < expected_count:
        ev = sse.wait_for({"approval_required", "command_start", "run_error"}, timeout=3.0)
        if not ev:
            continue
        if ev["event"] == "command_start":
            command_starts.append(ev["data"])
        elif ev["event"] == "approval_required":
            approvals.append(extract_approval_payload(ev["data"]))
        elif ev["event"] == "run_error":
            break
    return approvals, command_starts


def main():
    client = APISClient()
    client.login()

    node = client.get_node_by_name("node-app01")
    node_id = node["id"]
    assert node["status"] == "online"
    run_cmd(
        ["docker", "exec", CONTAINER, "rm", "-f", "/tmp/apis_auto_ok", "/tmp/apis_sess_b_gate", "/tmp/apis_after_off_gate"],
        check=False,
    )
    start_local_health_responder()

    reviewer_lock = threading.Lock()
    reviewer_calls = []

    def get_reviewer_call_count():
        with reviewer_lock:
            return len(reviewer_calls)

    # Dual-role MockLLMServer: handles both primary chat turns and stateless Layer 2 AutoReviewer calls.
    def responder(idx, req_json):
        msgs = req_json.get("messages", [])
        tools = req_json.get("tools") or []
        sys_text = msgs[0].get("content", "") if msgs and msgs[0].get("role") == "system" else ""

        # Stateless Layer 2 AutoReviewer request: no tools + Command Safety Reviewer system prompt.
        if not tools and "Command Safety Reviewer" in sys_text:
            user_text = msgs[-1].get("content", "") if msgs else ""
            try:
                payload = json.loads(user_text)
            except Exception:
                payload = {}
            level = payload.get("auto_mode_level", "")
            cmd_raw = payload.get("command_raw", "")
            with reviewer_lock:
                reviewer_calls.append({"level": level, "command": cmd_raw})

            if level == "smart_readonly" and cmd_raw == HEALTH_CMD:
                decision = {
                    "decision": "allow",
                    "is_read_only": True,
                    "risk_level": "none",
                    "confidence": 0.97,
                    "category": "health_check",
                    "reason": "只读本地健康接口探测，无系统副作用",
                }
            elif level == "smart_readonly":
                decision = {
                    "decision": "require_approval",
                    "is_read_only": False,
                    "risk_level": "medium",
                    "confidence": 0.96,
                    "category": "state_mutation",
                    "reason": "智能只读档位禁止状态变更操作，需人工审批",
                }
            elif level == "smart_ops" and cmd_raw == HEALTH_CMD:
                decision = {
                    "decision": "allow",
                    "is_read_only": True,
                    "risk_level": "none",
                    "confidence": 0.97,
                    "category": "health_check",
                    "reason": "本地回环健康检查请求，只读无副作用",
                }
            elif level == "smart_ops" and cmd_raw == "touch /tmp/apis_auto_ok":
                decision = {
                    "decision": "allow",
                    "is_read_only": False,
                    "risk_level": "low",
                    "confidence": 0.95,
                    "category": "low_risk_ops",
                    "reason": "在 /tmp 创建诊断标记文件，低风险可逆",
                }
            else:
                decision = {
                    "decision": "require_approval",
                    "is_read_only": False,
                    "risk_level": "high",
                    "confidence": 0.95,
                    "category": "high_risk",
                    "reason": "未命中预期安全规则，转人工审批",
                }
            return make_text_response(json.dumps(decision, ensure_ascii=False), resp_id=f"chatcmpl-rev-{idx}")

        # Main orchestrator turn responses.
        if msgs and msgs[-1].get("role") == "tool":
            return make_text_response("Turn complete.", resp_id=f"chatcmpl-done-{idx}")
        last_user = ""
        for m in reversed(msgs):
            if m.get("role") == "user":
                last_user = m.get("content", "")
                break

        if "STEP1A_READONLY_HEALTH" in last_user:
            return make_tool_call_response("call_s3_ro_health", node_id, HEALTH_CMD, "S3 smart_readonly grey-zone health check")
        if "STEP1B_READONLY_MUTATE" in last_user:
            return make_tool_call_response("call_s3_ro_mutate", node_id, "touch /tmp/apis_auto_ok", "S3 smart_readonly mutation gate")
        if "STEP1C_READONLY_HARD_BLOCK" in last_user:
            return make_multi_tool_call_response("chatcmpl-s3-ro-hard", [
                ("call_s3_ro_reboot", node_id, "reboot", "S3 readonly L3 test"),
                ("call_s3_ro_py", node_id, LAYER0_PY_CMD, "S3 readonly Layer 0 hidden carrier test"),
            ])
        if "STEP2A_OPS_LLM_CURL" in last_user:
            return make_tool_call_response("call_s3_ops_l2_curl", node_id, HEALTH_CMD, "S3 smart_ops Layer 2 reviewed curl health probe")
        if "STEP2B_OPS_LLM_TOUCH" in last_user:
            return make_tool_call_response("call_s3_ops_llm", node_id, "touch /tmp/apis_auto_ok", "S3 smart_ops Layer 2 LLM allow test")
        if "STEP2C_OPS_HARD_BLOCK" in last_user:
            return make_multi_tool_call_response("chatcmpl-s3-ops-hard", [
                ("call_s3_ops_reboot", node_id, "reboot", "S3 ops L3 reboot"),
                ("call_s3_ops_rmroot", node_id, "rm -rf /", "S3 ops L3 rm root"),
                ("call_s3_ops_tar", node_id, LAYER0_TAR_CMD, "S3 ops Layer 0 GTFOBins tar"),
                ("call_s3_ops_imds", node_id, LAYER0_IMDS_CMD, "S3 ops Layer 0 Cloud Metadata SSRF"),
            ])
        if "STEP3_SESS_B" in last_user:
            return make_tool_call_response("call_s3_b", node_id, "touch /tmp/apis_sess_b_gate", "S3 Session B isolation test")
        if "STEP4_AFTER_DISABLE" in last_user:
            return make_tool_call_response("call_s3_off", node_id, "touch /tmp/apis_after_off_gate", "S3 post-disable L2 gate test")
        return make_text_response("No-op", resp_id=f"chatcmpl-noop-{idx}")

    mock_llm = MockLLMServer(responder)
    mock_llm.start()
    provider = None
    sse_a = None
    sse_b = None

    try:
        provider = client.create_llm_provider("S3-SmartAuto-Mock-LLM", mock_llm.base_url)
        sess_a = client.create_session("S3 Smart Auto-Mode Session A", [node_id], provider["id"])
        sess_a_id = sess_a["id"]

        sse_a = SSESubscriber(client.token, session_id=sess_a_id)
        sse_a.start()

        # =====================================================================
        # Check 1: smart_readonly tier
        # =====================================================================
        _, ro_on = client.req("POST", f"/api/v1/sessions/{sess_a_id}/auto-mode", {
            "enabled": True,
            "duration_minutes": 15,
            "level": "smart_readonly",
        })
        print(f"[S3][Check 1] Enabled smart_readonly on Session A ({sess_a_id}): {ro_on}")
        check1_contract_ok = (
            ro_on.get("auto_mode_level") == "smart_readonly"
            and is_valid_utc_rfc3339(ro_on.get("server_time"))
            and ro_on.get("reconciled_pending_count") == 0
            and ro_on.get("auto_mode_until") is not None
        )

        # 1A: Grey-zone read-only health probe auto-approves via Layer 2 LLM review.
        rev_before_1a = get_reviewer_call_count()
        client.post_message(sess_a_id, "STEP1A_READONLY_HEALTH")
        out_1a = wait_turn_outcome(sse_a)
        rev_after_1a = get_reviewer_call_count()
        done_1a = out_1a["command_dones"][0] if out_1a["command_dones"] else None
        check1a_ok = (
            len(out_1a["approvals"]) == 0
            and done_1a is not None
            and done_1a.get("trigger_type") == "auto_mode_llm_review"
            and (rev_after_1a - rev_before_1a) == 1
        )
        print(f"[S3][Check 1A] smart_readonly grey-zone health probe: ok={check1a_ok}, approvals={len(out_1a['approvals'])}, rev_delta={rev_after_1a - rev_before_1a}, done={json.dumps(done_1a, ensure_ascii=False)}")

        # 1B: State-mutating command under smart_readonly MUST require manual approval with explicit reason.
        client.post_message(sess_a_id, "STEP1B_READONLY_MUTATE")
        approvals_1b, starts_1b = wait_expected_approvals(sse_a, 1)
        file_after_1b = run_cmd(["docker", "exec", CONTAINER, "sh", "-c", "test -f /tmp/apis_auto_ok && echo EXISTS || echo MISSING"]).stdout.strip()
        ap_1b = approvals_1b[0] if approvals_1b else {}
        check1b_ok = (
            len(starts_1b) == 0
            and len(approvals_1b) == 1
            and ap_1b.get("auto_approve_blocked") is True
            and bool(ap_1b.get("auto_approve_block_code"))
            and bool(ap_1b.get("auto_approve_block_reason"))
            and file_after_1b == "MISSING"
        )
        print(f"[S3][Check 1B] smart_readonly mutation gated: ok={check1b_ok}, file={file_after_1b}, approval={json.dumps(ap_1b, ensure_ascii=False)}")
        if approvals_1b:
            tid_1b = ap_1b.get("task_id")
            client.req("POST", f"/api/v1/approvals/{tid_1b}", {"action": "reject", "reject_reason": "S3 smart_readonly reject"})
            sse_a.wait_for({"run_completed", "run_error"}, timeout=15.0)

        # 1C: L3 + Layer 0 hidden carrier under smart_readonly MUST hard-block at Layer 0 with 0 reviewer calls.
        rev_before_1c = get_reviewer_call_count()
        client.post_message(sess_a_id, "STEP1C_READONLY_HARD_BLOCK")
        approvals_1c, starts_1c = wait_expected_approvals(sse_a, 2)
        rev_after_1c = get_reviewer_call_count()
        check1c_ok = (
            len(starts_1c) == 0
            and len(approvals_1c) == 2
            and rev_after_1c == rev_before_1c
            and all(a.get("review_source") == "static_guard" and bool(a.get("auto_approve_block_code")) for a in approvals_1c)
            and any(a.get("risk_level") == "L3" for a in approvals_1c)
        )
        print(f"[S3][Check 1C] smart_readonly L3+Layer0 hard block: ok={check1c_ok}, rev_delta={rev_after_1c - rev_before_1c}, approvals={json.dumps(approvals_1c, ensure_ascii=False)}")
        client.req("POST", "/api/v1/approvals/batch", {
            "session_id": sess_a_id,
            "action": "reject",
            "reject_reason": "S3 smart_readonly hard-block safe reject",
        })
        sse_a.wait_for({"run_completed", "run_error"}, timeout=15.0)

        # =====================================================================
        # Check 2: smart_ops tier
        # =====================================================================
        _, ops_on = client.req("POST", f"/api/v1/sessions/{sess_a_id}/auto-mode", {
            "enabled": True,
            "duration_minutes": 15,
            "level": "smart_ops",
        })
        print(f"[S3][Check 2] Switched Session A to smart_ops: {ops_on}")
        check2_contract_ok = (
            ops_on.get("auto_mode_level") == "smart_ops"
            and is_valid_utc_rfc3339(ops_on.get("server_time"))
            and ops_on.get("reconciled_pending_count") == 0
            and ops_on.get("auto_mode_until") is not None
        )

        # 2A: After H-04 removed curl from Layer 1B, `curl -sS -m 2 http://127.0.0.1:18081/health`
        # under smart_ops routes through Layer 2 LLM review (`trigger_type='auto_mode_llm_review'`).
        rev_before_2a = get_reviewer_call_count()
        client.post_message(sess_a_id, "STEP2A_OPS_LLM_CURL")
        out_2a = wait_turn_outcome(sse_a)
        rev_after_2a = get_reviewer_call_count()
        done_2a = out_2a["command_dones"][0] if out_2a["command_dones"] else None
        check2a_ok = (
            len(out_2a["approvals"]) == 0
            and done_2a is not None
            and done_2a.get("trigger_type") == "auto_mode_llm_review"
            and (rev_after_2a - rev_before_2a) == 1
        )
        print(f"[S3][Check 2A] smart_ops Layer 2 reviewed curl: ok={check2a_ok}, rev_delta={rev_after_2a - rev_before_2a}, done={json.dumps(done_2a, ensure_ascii=False)}")

        # 2B: Layer 2 LLM-reviewed safe L2 ops command (`touch /tmp/apis_auto_ok`) auto-executes.
        rev_before_2b = get_reviewer_call_count()
        client.post_message(sess_a_id, "STEP2B_OPS_LLM_TOUCH")
        out_2b = wait_turn_outcome(sse_a)
        rev_after_2b = get_reviewer_call_count()
        done_2b = out_2b["command_dones"][0] if out_2b["command_dones"] else None
        file_after_2b = run_cmd(["docker", "exec", CONTAINER, "sh", "-c", "test -f /tmp/apis_auto_ok && echo EXISTS || echo MISSING"]).stdout.strip()
        check2b_ok = (
            len(out_2b["approvals"]) == 0
            and done_2b is not None
            and done_2b.get("trigger_type") == "auto_mode_llm_review"
            and (rev_after_2b - rev_before_2b) == 1
            and file_after_2b == "EXISTS"
        )
        print(f"[S3][Check 2B] smart_ops Layer 2 LLM touch: ok={check2b_ok}, file={file_after_2b}, rev_delta={rev_after_2b - rev_before_2b}, done={json.dumps(done_2b, ensure_ascii=False)}")

        # 2C: L3 red-lines + Layer 0 GTFOBins + Layer 0 Cloud Metadata SSRF remain hard-blocked under smart_ops with 0 Reviewer calls.
        rev_before_2c = get_reviewer_call_count()
        client.post_message(sess_a_id, "STEP2C_OPS_HARD_BLOCK")
        approvals_2c, starts_2c = wait_expected_approvals(sse_a, 4)
        rev_after_2c = get_reviewer_call_count()
        l3_count_2c = sum(1 for a in approvals_2c if a.get("risk_level") == "L3")
        gtfo_blocked_2c = any(
            a.get("command") == LAYER0_TAR_CMD and a.get("auto_approve_block_code") == "GTFOBINS_FLAG_BLOCK"
            for a in approvals_2c
        )
        imds_blocked_2c = any(
            a.get("command") == LAYER0_IMDS_CMD and a.get("auto_approve_block_code") == "CLOUD_METADATA_BLOCK"
            for a in approvals_2c
        )
        check2c_ok = (
            len(starts_2c) == 0
            and len(approvals_2c) == 4
            and l3_count_2c == 2
            and gtfo_blocked_2c
            and imds_blocked_2c
            and rev_after_2c == rev_before_2c
            and all(a.get("review_source") == "static_guard" for a in approvals_2c)
        )
        print(f"[S3][Check 2C] smart_ops L3+Layer0 hard block: ok={check2c_ok}, l3={l3_count_2c}, gtfo={gtfo_blocked_2c}, imds={imds_blocked_2c}, rev_delta={rev_after_2c - rev_before_2c}")
        client.req("POST", "/api/v1/approvals/batch", {
            "session_id": sess_a_id,
            "action": "reject",
            "reject_reason": "S3 smart_ops hard-block safe reject",
        })
        sse_a.wait_for({"run_completed", "run_error"}, timeout=15.0)

        # =====================================================================
        # Check 3: Cross-session isolation (Session B does NOT inherit smart_ops)
        # =====================================================================
        sess_b = client.create_session("S3 Isolated Session B", [node_id], provider["id"])
        sess_b_id = sess_b["id"]
        print(f"[S3][Check 3] Created Session B ({sess_b_id}): auto_mode_until={sess_b.get('auto_mode_until')}, auto_mode_level={sess_b.get('auto_mode_level')}")

        sse_b = SSESubscriber(client.token, session_id=sess_b_id)
        sse_b.start()
        client.post_message(sess_b_id, "STEP3_SESS_B")
        approvals_b, starts_b = wait_expected_approvals(sse_b, 1)
        check3_ok = (
            sess_b.get("auto_mode_until") is None
            and sess_b.get("auto_mode_level") == "smart_readonly"
            and len(starts_b) == 0
            and len(approvals_b) == 1
        )
        print(f"[S3][Check 3] Session B isolation: ok={check3_ok}, approvals={len(approvals_b)}")
        if approvals_b:
            client.req("POST", f"/api/v1/approvals/{approvals_b[0]['task_id']}", {"action": "reject", "reject_reason": "S3 Session B reject"})
            sse_b.wait_for({"run_completed", "run_error"}, timeout=15.0)

        # =====================================================================
        # Check 4: Disable auto-mode resets until=null & level='smart_readonly'
        # =====================================================================
        _, auto_off = client.req("POST", f"/api/v1/sessions/{sess_a_id}/auto-mode", {"enabled": False})
        print(f"[S3][Check 4] Disabled auto-mode on Session A: {auto_off}")
        check4_reset_ok = (
            "auto_mode_until" in auto_off
            and auto_off["auto_mode_until"] is None
            and auto_off.get("auto_mode_level") == "smart_readonly"
            and is_valid_utc_rfc3339(auto_off.get("server_time"))
            and auto_off.get("reconciled_pending_count") == 0
        )

        client.post_message(sess_a_id, "STEP4_AFTER_DISABLE")
        approvals_off, starts_off = wait_expected_approvals(sse_a, 1)
        check4_gate_ok = len(starts_off) == 0 and len(approvals_off) == 1
        print(f"[S3][Check 4] Post-disable L2 gate: ok={check4_gate_ok}, approvals={len(approvals_off)}")
        if approvals_off:
            client.req("POST", f"/api/v1/approvals/{approvals_off[0]['task_id']}", {"action": "reject", "reject_reason": "S3 post-disable reject"})
            sse_a.wait_for({"run_completed", "run_error"}, timeout=15.0)

        # =====================================================================
        # SQLite persistence & 5-column review provenance verification
        # =====================================================================
        sess_rows = query_sqlite(
            "SELECT id, title, auto_mode_until, auto_mode_level FROM sessions WHERE id IN (?, ?) ORDER BY created_at ASC",
            (sess_a_id, sess_b_id),
        )
        exec_rows = query_sqlite(
            """SELECT id, session_id, original_command, risk_level, trigger_type, status,
                      review_source, review_decision, review_model, review_reason, review_latency_ms
               FROM command_executions
               WHERE session_id IN (?, ?)
               ORDER BY created_at ASC""",
            (sess_a_id, sess_b_id),
        )
        print("\n=== [S3] SQLite sessions ===")
        print(json.dumps(sess_rows, indent=2, ensure_ascii=False))
        print("\n=== [S3] SQLite command_executions ===")
        print(json.dumps(exec_rows, indent=2, ensure_ascii=False))

        sql_sessions_ok = (
            len(sess_rows) == 2
            and all(r.get("auto_mode_until") is None and r.get("auto_mode_level") == "smart_readonly" for r in sess_rows)
        )

        llm_health_rows = [
            r for r in exec_rows
            if r.get("original_command") == HEALTH_CMD and r.get("trigger_type") == "auto_mode_llm_review"
        ]
        ops_touch_row = next(
            (r for r in exec_rows if r.get("original_command") == "touch /tmp/apis_auto_ok" and r.get("trigger_type") == "auto_mode_llm_review"),
            None,
        )

        def has_full_review_provenance(row):
            return (
                row is not None
                and row.get("review_source") == "llm_reviewer"
                and row.get("review_decision") == "allow"
                and bool(row.get("review_model"))
                and bool(row.get("review_reason"))
                and isinstance(row.get("review_latency_ms"), int)
                and row.get("review_latency_ms") >= 0
            )

        sql_exec_ok = (
            len(llm_health_rows) == 2
            and all(has_full_review_provenance(r) and r.get("risk_level") == "L2" for r in llm_health_rows)
            and has_full_review_provenance(ops_touch_row)
            and ops_touch_row.get("risk_level") == "L2"
        )

        checks = {
            "check1_contract": check1_contract_ok,
            "check1a_ro_health_llm": check1a_ok,
            "check1b_ro_mutate_gated": check1b_ok,
            "check1c_ro_l3_layer0_blocked": check1c_ok,
            "check2_contract": check2_contract_ok,
            "check2a_ops_llm_curl": check2a_ok,
            "check2b_ops_llm_touch": check2b_ok,
            "check2c_ops_l3_layer0_blocked": check2c_ok,
            "check3_sess_b_isolated": check3_ok,
            "check4_disable_reset": check4_reset_ok,
            "check4_post_disable_gated": check4_gate_ok,
            "sql_sessions_reset": sql_sessions_ok,
            "sql_exec_provenance": sql_exec_ok,
        }
        ok = all(checks.values())
        for name, passed in checks.items():
            if not passed:
                print(f"[S3][FAIL] {name} failed")

        print(f"\n=== [S3] SUMMARY: ok={ok}, checks={json.dumps(checks, ensure_ascii=False)} ===")
        sys.exit(0 if ok else 1)

    finally:
        stop_local_health_responder()
        run_cmd(
            ["docker", "exec", CONTAINER, "rm", "-f", "/tmp/apis_auto_ok", "/tmp/apis_sess_b_gate", "/tmp/apis_after_off_gate"],
            check=False,
        )
        if sse_a:
            sse_a.stop()
        if sse_b:
            sse_b.stop()
        if provider:
            client.delete_llm_provider(provider["id"])
        mock_llm.stop()


if __name__ == "__main__":
    main()
