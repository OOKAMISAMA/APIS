#!/usr/bin/env python3
"""S4: Relay SSRF resistance, max_connections enforcement, and end-to-end TLS ciphertext verification.

Verifies:
1a. From node-db01, attempting HTTP proxy, HTTP CONNECT proxy, and SOCKS5 proxy
    against node-gw01:9443 (172.29.0.10:9443) cannot SSRF to any non-server.addr target.
1b. Opening >32 concurrent connections to 172.29.0.10:9443 triggers relay rejection
    (`relay connection rejected: max_connections reached`).
2.  `tcpdump` on node-gw01 port 9443 captures real node-db01 traffic containing:
    - real node_secret in HTTPS request through 172.29.0.10:9443
    - real PostgreSQL command & DB output (`S4_DB_SECRET_ECHO_MARKER_987654|ready`)
    Scanning raw pcap bytes proves ZERO plaintext leak of node_secret, command text,
    or DB output, while SQLite confirms apis-server received the full DB output.
"""

import json
import os
import re
import subprocess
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

GW_CONTAINER = "apis-e2e-node-gw01"
DB_CONTAINER = "apis-e2e-node-db01"
RELAY_ADDR = "172.29.0.10:9443"
DB_CFG_HOST = "/mnt/d/GitHub/APIS/tests/e2e/runtime/nodes/node-db01/config.yaml"
DB_MARKER = "S4_DB_SECRET_ECHO_MARKER_987654"


def read_db_node_secret():
    with open(DB_CFG_HOST, "r", encoding="utf-8") as f:
        text = f.read()
    m = re.search(r'node_secret:\s*"([^"]+)"', text)
    if not m:
        raise RuntimeError("Could not parse node_secret from node-db01 config.yaml")
    return m.group(1)


def main():
    since_iso = ts_iso()
    client = APISClient()
    client.login()

    db_node = client.get_node_by_name("node-db01")
    db_node_id = db_node["id"]
    db_secret = read_db_node_secret()
    assert db_node["status"] == "online", f"node-db01 not online: {db_node['status']}"
    print(f"[S4] Target relay downstream node: name=node-db01 id={db_node_id} secret_prefix={db_secret[:12]}...")

    ok = True

    # === Part 1a: SSRF attempts (HTTP proxy, HTTP CONNECT, SOCKS5) ===
    print("\n=== [S4-1a] SSRF Proxy Attempts from node-db01 -> 172.29.0.10:9443 ===")
    ssrf_cases = [
        ("http_proxy_example", ["curl", "-sv", "--max-time", "5", "-x", f"http://{RELAY_ADDR}", "http://example.com"]),
        ("http_connect_example", ["curl", "-sv", "--max-time", "5", "-p", "-x", f"http://{RELAY_ADDR}", "https://example.com"]),
        ("socks5_internal_server", ["curl", "-sv", "--max-time", "5", "--socks5", RELAY_ADDR, "http://172.28.0.20:8080/api/v1/health"]),
    ]
    for name, cmd in ssrf_cases:
        p = run_cmd(["docker", "exec", DB_CONTAINER] + cmd, check=False, timeout=15)
        combined = (p.stdout or "") + "\n" + (p.stderr or "")
        snippet = "\n".join(combined.strip().splitlines()[:18])
        print(f"\n--- SSRF case: {name} (rc={p.returncode}) ---\n{snippet}")
        if "Example Domain" in combined or '"status":"ok"' in combined:
            print(f"[S4][FAIL] SSRF case {name} reached forbidden target!")
            ok = False

    # === Part 1b: max_connections (32) stress rejection ===
    print("\n=== [S4-1b] max_connections (>32) Flood Test on node-gw01:9443 ===")
    t_flood = ts_iso()
    flood_script = (
        "for i in $(seq 1 38); do (timeout 2 nc -N 172.29.0.10 9443 </dev/zero >/dev/null 2>&1) & done; "
        "wait 2>/dev/null || true"
    )
    run_cmd(["docker", "exec", DB_CONTAINER, "sh", "-c", flood_script], check=False, timeout=20)
    time.sleep(1.5)
    gw_logs = docker_logs_since(GW_CONTAINER, t_flood, tail=60)
    reject_lines = [ln for ln in gw_logs.splitlines() if "max_connections reached" in ln]
    print(f"[S4-1b] node-gw01 max_connections rejection log count: {len(reject_lines)}")
    for ln in reject_lines[:5]:
        print("  " + ln)
    if len(reject_lines) == 0:
        print("[S4][FAIL] Did not observe 'max_connections reached' rejection in node-gw01 logs!")
        ok = False

    # === Part 2: tcpdump on node-gw01:9443 + real DB command + node_secret TLS traffic ===
    print("\n=== [S4-2] tcpdump Capture on node-gw01 port 9443 (End-to-End TLS Verification) ===")
    pcap_in_gw = "/tmp/s4_relay_9443.pcap"
    run_cmd(["docker", "exec", GW_CONTAINER, "rm", "-f", pcap_in_gw], check=False)

    tcpdump_proc = subprocess.Popen(
        ["docker", "exec", GW_CONTAINER, "tcpdump", "-i", "any", "-nn", "-s", "0", "-U", "-w", pcap_in_gw, "tcp port 9443"],
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
    )
    time.sleep(1.5)

    mock_llm = None
    provider = None
    sse = None
    local_pcap = os.path.join(tempfile.gettempdir(), "s4_relay_9443.pcap")

    try:
        # 2a. Send an authenticated HTTPS request signed with node_db01's derived key via relay 172.29.0.10:9443
        import hashlib, hmac, secrets
        hb_body = '{"v":1,"msg_id":"s4_hb","type":"HEARTBEAT","ts":1700000000000,"payload":{"cpu_pct":1,"mem_pct":1,"disk_pct":1,"load_1m":0.1,"uptime_sec":1,"running_tasks":[]}}'
        ts_ms = str(int(time.time() * 1000))
        nonce_hex = secrets.token_hex(32)
        key_bytes = hashlib.sha256(db_secret.encode("utf-8")).digest()
        body_hash = hashlib.sha256(hb_body.encode("utf-8")).hexdigest()
        canonical = f"apis-http-req-v1|POST|/api/v1/agent/report|{db_node_id}|{ts_ms}|{nonce_hex}|{body_hash}"
        sig_hex = hmac.new(key_bytes, canonical.encode("utf-8"), hashlib.sha256).hexdigest()

        auth_probe = run_cmd([
            "docker", "exec", DB_CONTAINER, "curl", "-sS", "-o", "/dev/null", "-w", "HTTP %{http_code}",
            "--max-time", "5",
            "--resolve", "apis.local:9443:172.29.0.10",
            "-H", f"X-APIS-Node-ID: {db_node_id}",
            "-H", f"X-APIS-Timestamp: {ts_ms}",
            "-H", f"X-APIS-Nonce: {nonce_hex}",
            "-H", f"X-APIS-Signature: {sig_hex}",
            "-H", "Content-Type: application/json",
            "-d", hb_body,
            "https://apis.local:9443/api/v1/agent/report",
        ], check=False)
        auth_probe_out = auth_probe.stdout.strip()
        print(f"[S4-2a] Authenticated HMAC TLS request via relay -> {auth_probe_out} {auth_probe.stderr.strip()}")
        if "HTTP 200" not in auth_probe_out:
            print(f"[S4][FAIL] Expected HTTP 200 for authenticated TLS request via relay, got: {auth_probe_out}")
            ok = False

        # 2b. Execute a real PostgreSQL query command on node-db01 via APIS Orchestrator over WSS relay
        pg_cmd = (
            f"sh -c \"PGPASSWORD='AppSecret123!' psql -h 127.0.0.1 -U appuser -d appdb "
            f"-tAc \\\"SELECT '{DB_MARKER}|' || status FROM health_check LIMIT 1;\\\"\""
        )

        def responder(idx, req_json):
            if idx == 0:
                return make_tool_call_response("call_s4_pg", db_node_id, pg_cmd, "S4 E2E TLS DB query test", timeout_sec=30)
            return make_text_response("S4 DB query completed.")

        mock_llm = MockLLMServer(responder)
        mock_llm.start()
        provider = client.create_llm_provider("S4-Mock-LLM", mock_llm.base_url)
        sess = client.create_session("S4 Relay TLS Ciphertext Test", [db_node_id], provider["id"])
        sess_id = sess["id"]

        sse = SSESubscriber(client.token, session_id=sess_id)
        sse.start()

        client.post_message(sess_id, "Query health_check on isolated node-db01")
        ev_done = sse.wait_for("command_done", timeout=30, auto_approve_client=client)
        if not ev_done:
            raise RuntimeError("Did not receive command_done for node-db01 DB query")
        task_id = ev_done["data"]["task_id"]
        sse.wait_for({"run_completed", "run_error"}, timeout=15)

        time.sleep(1.0)
        # Stop tcpdump cleanly inside container
        run_cmd(["docker", "exec", GW_CONTAINER, "pkill", "-INT", "tcpdump"], check=False)
        try:
            _, td_err = tcpdump_proc.communicate(timeout=5)
        except subprocess.TimeoutExpired:
            tcpdump_proc.kill()
            _, td_err = tcpdump_proc.communicate()
        print(f"[S4-2] tcpdump stderr summary:\n{td_err.strip()}")

        # Show packet summary from tcpdump -r
        pkt_summary = run_cmd(["docker", "exec", GW_CONTAINER, "tcpdump", "-nn", "-r", pcap_in_gw], check=False)
        pkt_lines = [ln for ln in (pkt_summary.stdout or "").splitlines() if ln.strip()]
        print(f"[S4-2] Captured {len(pkt_lines)} TCP packets on port 9443 (first 10):")
        for ln in pkt_lines[:10]:
            print("  " + ln)

        # Copy pcap out and search raw binary bytes for ANY plaintext leak
        run_cmd(["docker", "cp", f"{GW_CONTAINER}:{pcap_in_gw}", local_pcap])
        with open(local_pcap, "rb") as f:
            pcap_bytes = f.read()
        print(f"[S4-2] Raw pcap size: {len(pcap_bytes)} bytes")

        forbidden_plaintexts = [
            ("full_node_secret", db_secret.encode()),
            ("node_secret_prefix", db_secret[:16].encode()),
            ("db_echo_marker", DB_MARKER.encode()),
            ("pg_password", b"AppSecret123!"),
            ("sql_table_name", b"health_check"),
            ("command_psql", b"psql -h 127.0.0.1"),
            ("exec_req_type", b"EXEC_REQ"),
            ("exec_stream_type", b"EXEC_STREAM"),
        ]
        leaks = []
        print("\n=== [S4-2] Plaintext Search in Raw Relay PCAP ===")
        for label, needle in forbidden_plaintexts:
            count = pcap_bytes.count(needle)
            print(f"  {label:20s} ({needle.decode()}): {count} match(es)")
            if count > 0:
                leaks.append((label, count))

        # Verify TLS ClientHello SNI `apis.local` IS present (proves TLS handshake was genuinely captured!)
        sni_present = b"apis.local" in pcap_bytes
        print(f"  {'tls_sni_apis.local':20s} (expected in TLS ClientHello): {'FOUND' if sni_present else 'NOT FOUND'}")

        exec_rows = query_sqlite(
            "SELECT id, node_id, status, exit_code, output_text FROM command_executions WHERE id = ?",
            (task_id,),
        )
        print("\n=== [S4-2] SQLite command_executions (apis-server decrypted result) ===")
        print(json.dumps(exec_rows, indent=2, ensure_ascii=False))

        if len(pkt_lines) < 10:
            print(f"[S4][FAIL] Too few packets captured: {len(pkt_lines)}")
            ok = False
        if leaks:
            print(f"[S4][FAIL] Plaintext secrets/commands leaked in relay pcap: {leaks}")
            ok = False
        if not sni_present:
            print("[S4][FAIL] Expected TLS ClientHello SNI 'apis.local' not seen in pcap")
            ok = False
        if not exec_rows or f"{DB_MARKER}|ready" not in exec_rows[0]["output_text"]:
            print(f"[S4][FAIL] DB query did not return expected marker in SQLite: {exec_rows}")
            ok = False

        print(f"\n=== [S4] SUMMARY: ok={ok}, max_conn_rejects={len(reject_lines)}, pcap_packets={len(pkt_lines)}, plaintext_leaks={len(leaks)}, tls_sni_seen={sni_present} ===")
        sys.exit(0 if ok else 1)

    finally:
        run_cmd(["docker", "exec", GW_CONTAINER, "pkill", "-INT", "tcpdump"], check=False)
        run_cmd(["docker", "exec", GW_CONTAINER, "rm", "-f", pcap_in_gw], check=False)
        if os.path.exists(local_pcap):
            try:
                os.remove(local_pcap)
            except Exception:
                pass
        if sse:
            sse.stop()
        if provider:
            client.delete_llm_provider(provider["id"])
        if mock_llm:
            mock_llm.stop()


if __name__ == "__main__":
    main()
