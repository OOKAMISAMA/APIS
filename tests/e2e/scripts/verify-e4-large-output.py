#!/usr/bin/env python3
"""E4: Large output (>5MB) + ANSI color codes + non-printable/binary byte truncation test.

Verifies:
1. Agent memory does not spike during/after a >5MB output stream.
2. SQLite `command_executions` hard-truncates output at <= 1 MiB (1048576 bytes) with truncated=1.
3. LLM sanitization pipeline strips all ANSI escapes & non-printable/invalid-UTF8 bytes,
   and retains head 80 lines + omission marker + tail 80 lines (<= 8 KiB).
"""

import json
import re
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
ONE_MIB = 1048576
EIGHT_KIB = 8192

# Generates ~5.6 MiB (120,000 lines x ~49 bytes) with ANSI colors, control bytes (\x01\x02\x07\x7f),
# invalid UTF-8 bytes (\xff\xfe), plus a leading NUL byte via printf.
GEN_CMD = (
    "sh -c 'printf \"\\033[33mHEAD_NUL_TEST\\000\\001\\002\\033[0m\\n\"; "
    "awk \"BEGIN { for (i=1; i<=120000; i++) printf \\\"\\033[31mLINE_%06d\\033[0m \\001\\002\\007\\177\\377\\376\\033[1;32mpayload_ok\\033[0m\\n\\\", i }\"'"
)


def sample_agent_mem():
    st = run_cmd(["docker", "stats", "--no-stream", "--format", "{{.MemUsage}} | CPU={{.CPUPerc}}", CONTAINER]).stdout.strip()
    rss = run_cmd(["docker", "exec", CONTAINER, "sh", "-c", "grep -E '^(VmRSS|VmHWM):' /proc/1/status"]).stdout.strip().replace("\n", "; ")
    return f"{st} ({rss})"


def main():
    client = APISClient()
    client.login()

    node = client.get_node_by_name("node-app01")
    node_id = node["id"]
    print(f"[E4] Target node: name={node['name']} id={node_id} status={node['status']}")
    assert node["status"] == "online"

    mem_before = sample_agent_mem()
    print(f"[E4] Agent memory BEFORE: {mem_before}")

    # Verify generator raw byte size independently on container (discarding output to wc -c)
    raw_bytes = int(run_cmd(["docker", "exec", CONTAINER, "sh", "-c", f"{GEN_CMD} | wc -c"]).stdout.strip())
    print(f"[E4] Verified generator raw output size: {raw_bytes} bytes ({raw_bytes / (1024*1024):.2f} MiB)")
    assert raw_bytes > 5 * 1024 * 1024, f"Generator produced < 5 MiB: {raw_bytes}"

    def responder(idx, req_json):
        if idx == 0:
            return make_tool_call_response("call_e4_bigout", node_id, GEN_CMD, "E4 5MB ANSI/binary output test", timeout_sec=60)
        return make_text_response("E4 observed sanitized output.")

    mock_llm = MockLLMServer(responder)
    mock_llm.start()
    provider = None
    sse = None

    mem_samples = []
    stop_sampling = threading.Event()

    def sampler():
        while not stop_sampling.is_set():
            try:
                mem_samples.append((time.time(), sample_agent_mem()))
            except Exception:
                pass
            time.sleep(0.5)

    try:
        provider = client.create_llm_provider("E4-Mock-LLM", mock_llm.base_url)
        sess = client.create_session("E4 Large Output & ANSI Truncation", [node_id], provider["id"])
        sess_id = sess["id"]

        sse = SSESubscriber(client.token, session_id=sess_id)
        sse.start()

        sampler_t = threading.Thread(target=sampler, daemon=True)
        sampler_t.start()

        client.post_message(sess_id, "Generate 5MB+ ANSI and binary output")
        ev_start = sse.wait_for("command_start", timeout=20, auto_approve_client=client)
        if not ev_start:
            raise RuntimeError("Did not receive command_start")
        task_id = ev_start["data"]["task_id"]
        print(f"[E4] command_start task_id={task_id}")

        ev_done = sse.wait_for("command_done", timeout=60)
        if not ev_done:
            raise RuntimeError("Did not receive command_done")
        print(f"[E4] command_done: {json.dumps(ev_done['data'], ensure_ascii=False)}")

        sse.wait_for({"run_completed", "run_error"}, timeout=20)
        stop_sampling.set()
        sampler_t.join(timeout=2)

        mem_after = sample_agent_mem()
        print("\n=== [E4] Agent Memory Samples ===")
        print(f"  BEFORE: {mem_before}")
        for idx, (_, s) in enumerate(mem_samples[:10]):
            print(f"  DURING[{idx}]: {s}")
        print(f"  AFTER : {mem_after}")

        # Query SQLite command_executions
        exec_rows = query_sqlite(
            "SELECT id, status, exit_code, truncated, duration_ms, LENGTH(CAST(output_text AS BLOB)) AS output_bytes, output_text FROM command_executions WHERE id = ?",
            (task_id,),
        )
        assert len(exec_rows) == 1
        rec = exec_rows[0]
        audit_text = rec["output_text"]
        audit_bytes = rec["output_bytes"]
        audit_lines = audit_text.splitlines()
        print("\n=== [E4] SQLite command_executions Summary ===")
        print(json.dumps({
            "id": rec["id"],
            "status": rec["status"],
            "exit_code": rec["exit_code"],
            "truncated": rec["truncated"],
            "duration_ms": rec["duration_ms"],
            "output_bytes": audit_bytes,
            "audit_line_count": len(audit_lines),
            "audit_has_raw_ansi": ("\x1b[" in audit_text),
            "audit_first_line_repr": repr(audit_lines[0]) if audit_lines else "",
            "audit_last_line_repr": repr(audit_lines[-1]) if audit_lines else "",
        }, indent=2, ensure_ascii=False))

        # Inspect LLM Call #2 tool message
        assert len(mock_llm.requests) >= 2, f"Expected >=2 LLM requests, got {len(mock_llm.requests)}"
        llm_tool_msgs = [m for m in mock_llm.requests[1]["body"]["messages"] if m.get("role") == "tool"]
        assert llm_tool_msgs, "No tool message in LLM Call #2"
        tool_content = llm_tool_msgs[-1]["content"]
        marker_prefix = "\noutput:\n"
        assert marker_prefix in tool_content, f"Missing output section in tool message: {tool_content[:200]!r}"
        llm_output = tool_content.split(marker_prefix, 1)[1]
        llm_output_bytes = len(llm_output.encode("utf-8"))
        llm_lines = llm_output.splitlines()

        has_ansi = ("\x1b" in llm_output) or ("\u009b" in llm_output)
        bad_ctrl = [
            (i, ord(ch))
            for i, ch in enumerate(llm_output)
            if (ord(ch) < 0x20 and ch not in ("\n", "\t")) or ord(ch) == 0x7F or (0x80 <= ord(ch) <= 0x9F)
        ]
        omission_idx = [i for i, ln in enumerate(llm_lines) if ln.startswith("[... 已省略中间 ") and "行日志" in ln]
        head_count = omission_idx[0] if omission_idx else -1
        tail_count = (len(llm_lines) - omission_idx[0] - 1) if omission_idx else -1

        print("\n=== [E4] LLM Sanitized Tool Output Summary ===")
        print(json.dumps({
            "llm_output_bytes": llm_output_bytes,
            "llm_total_lines": len(llm_lines),
            "head_lines_count": head_count,
            "tail_lines_count": tail_count,
            "omission_marker": llm_lines[omission_idx[0]] if omission_idx else None,
            "has_ansi": has_ansi,
            "bad_control_chars_count": len(bad_ctrl),
            "head_first_3": llm_lines[:3],
            "head_last_2": llm_lines[max(0, head_count - 2):head_count] if head_count > 0 else [],
            "tail_first_2": llm_lines[omission_idx[0] + 1:omission_idx[0] + 3] if omission_idx else [],
            "tail_last_3": llm_lines[-3:],
        }, indent=2, ensure_ascii=False))

        # Parse VmHWM (peak RSS in kB) to assert memory did not spike
        hwm_match = re.search(r"VmHWM:\s+(\d+)\s+kB", mem_after)
        vm_hwm_mb = (int(hwm_match.group(1)) / 1024.0) if hwm_match else -1.0
        print(f"\n[E4] Agent Peak RSS (VmHWM): {vm_hwm_mb:.2f} MiB")

        ok = True
        if vm_hwm_mb <= 0 or vm_hwm_mb >= 40.0:
            print(f"[E4][FAIL] Agent VmHWM too high: {vm_hwm_mb:.2f} MiB")
            ok = False
        if rec["truncated"] != 1:
            print(f"[E4][FAIL] command_executions.truncated = {rec['truncated']} (expected 1)")
            ok = False
        if audit_bytes > ONE_MIB or audit_bytes < ONE_MIB - 16:
            print(f"[E4][FAIL] command_executions output_bytes = {audit_bytes} (expected hard cap at ~{ONE_MIB})")
            ok = False
        if has_ansi or len(bad_ctrl) > 0:
            print(f"[E4][FAIL] LLM output still contains ANSI={has_ansi} or control chars={bad_ctrl[:5]}")
            ok = False
        if head_count != 80 or tail_count != 80:
            print(f"[E4][FAIL] Expected head=80 + tail=80 lines, got head={head_count}, tail={tail_count}")
            ok = False
        if llm_output_bytes > EIGHT_KIB:
            print(f"[E4][FAIL] LLM output bytes = {llm_output_bytes} > {EIGHT_KIB}")
            ok = False

        print(f"\n=== [E4] SUMMARY: ok={ok}, audit_bytes={audit_bytes}, llm_bytes={llm_output_bytes}, head={head_count}, tail={tail_count}, peak_rss_mb={vm_hwm_mb:.2f} ===")
        sys.exit(0 if ok else 1)

    finally:
        stop_sampling.set()
        if sse:
            sse.stop()
        if provider:
            client.delete_llm_provider(provider["id"])
        mock_llm.stop()


if __name__ == "__main__":
    main()
