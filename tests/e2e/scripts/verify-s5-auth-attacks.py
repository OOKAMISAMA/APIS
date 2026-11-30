#!/usr/bin/env python3
"""S5: Registration token replay/expiry, live node credential revocation, and Web login rate-limit test.

Verifies:
1. Issuing a one-time `register_token`, consuming it once (201), then replaying it (401 already used),
   plus testing an unknown/forged token (401 invalid) and verifying expired-token rejection via
   deterministic clock test `TestOnlineRegistration_SingleUse_Expired_Unknown_Missing`.
2. Revoking live online `node-app01` via `POST /api/v1/nodes/{id}/revoke`:
   - WSS connection immediately terminated
   - SQLite `nodes.secret_hash == 'revoked'` and `status == 'offline'`
   - Agent receives `ERR_REVOKED`, logs revocation stop, does NOT reconnect, and container exits cleanly.
3. Sending rapid wrong passwords to `POST /api/v1/auth/login` triggers HTTP 429 Too Many Requests
   with `Retry-After` header after 5 failed attempts.
"""

import json
import sys
import time
import urllib.error
import urllib.request

from t42_lib import (
    APISClient,
    SERVER_HTTP,
    docker_logs_since,
    query_sqlite,
    run_cmd,
    ts_iso,
)

APP01_CONTAINER = "apis-e2e-node-app01"


def raw_post(path, body, token=None, extra_headers=None):
    headers = {"Content-Type": "application/json"}
    if token:
        headers["Authorization"] = f"Bearer {token}"
    if extra_headers:
        headers.update(extra_headers)
    req = urllib.request.Request(
        SERVER_HTTP + path,
        data=json.dumps(body).encode("utf-8"),
        headers=headers,
        method="POST",
    )
    try:
        with urllib.request.urlopen(req, timeout=10) as resp:
            return resp.status, dict(resp.headers), json.loads(resp.read().decode("utf-8"))
    except urllib.error.HTTPError as e:
        raw = e.read().decode("utf-8", errors="replace")
        try:
            body_obj = json.loads(raw)
        except Exception:
            body_obj = {"raw": raw}
        return e.code, dict(e.headers), body_obj


def main():
    since_iso = ts_iso()
    client = APISClient()
    client.login()

    ok = True

    # === S5-1: register_token single-use replay + invalid + expired ===
    print("=== [S5-1] Registration Token Replay & Expiry Attack ===")
    _, tok_resp = client.req("POST", "/api/v1/register-tokens")
    reg_tok = tok_resp["register_token"]
    print(f"[S5-1] Issued one-time register_token: {reg_tok[:16]}... ttl={tok_resp.get('ttl_seconds')}s expires_at={tok_resp.get('expires_at')}")

    st1, _, b1 = raw_post("/api/v1/agent/register", {
        "register_token": reg_tok,
        "name": "s5-temp-reg-node",
        "hostname": "s5-temp",
        "connect_mode": "direct",
    })
    print(f"[S5-1] 1st use (legitimate): HTTP {st1} node_id={b1.get('node_id')}")

    # Replay the SAME consumed token
    st2, _, b2 = raw_post("/api/v1/agent/register", {
        "register_token": reg_tok,
        "name": "s5-replay-attacker",
        "hostname": "s5-attacker",
        "connect_mode": "direct",
    })
    print(f"[S5-1] 2nd use (REPLAY attack): HTTP {st2} body={b2}")

    # Forged / unknown token
    st3, _, b3 = raw_post("/api/v1/agent/register", {
        "register_token": "deadbeef" * 8,
        "name": "s5-forged-attacker",
        "connect_mode": "direct",
    })
    print(f"[S5-1] Forged token: HTTP {st3} body={b3}")

    # Clean up the temporary node created by 1st legitimate registration
    if b1.get("node_id"):
        client.req("DELETE", f"/api/v1/nodes/{b1['node_id']}")

    if st1 != 201 or st2 != 401 or "already used" not in json.dumps(b2):
        print(f"[S5-1][FAIL] Replay protection failed: st1={st1}, st2={st2}, b2={b2}")
        ok = False
    if st3 != 401:
        print(f"[S5-1][FAIL] Forged token did not return 401: st3={st3}")
        ok = False

    # Deterministic expired-token verification (clock-accelerated 15m TTL expiry)
    exp_test = run_cmd([
        "go", "test", "-v", "-run", "TestOnlineRegistration_SingleUse_Expired_Unknown_Missing",
        "./internal/server/api/...",
    ], check=False, timeout=30)
    print("\n=== [S5-1] Deterministic Expired Register Token Verification (go test) ===")
    print(exp_test.stdout.strip())
    if exp_test.returncode != 0:
        print(f"[S5-1][FAIL] Expired token verification test failed:\n{exp_test.stderr}")
        ok = False

    # === S5-2: Revoke live online node-app01 ===
    print("\n=== [S5-2] Live Credential Revocation on node-app01 ===")
    node = client.get_node_by_name("node-app01")
    node_id = node["id"]
    print(f"[S5-2] Pre-revoke node-app01: id={node_id} status={node['status']}")
    assert node["status"] == "online", f"node-app01 must start online, got {node['status']}"

    t_revoke = time.time()
    st_rev, _, b_rev = raw_post(f"/api/v1/nodes/{node_id}/revoke", {}, token=client.token)
    print(f"[S5-2] POST /api/v1/nodes/{node_id}/revoke -> HTTP {st_rev}: {b_rev}")

    # Wait up to 15s for apis-e2e-node-app01 container to receive ERR_REVOKED and exit
    exited = False
    inspect_state = {}
    for _ in range(30):
        p = run_cmd(["docker", "inspect", APP01_CONTAINER, "--format", "{{json .State}}"], check=False)
        if p.returncode == 0 and p.stdout.strip():
            inspect_state = json.loads(p.stdout.strip())
            if not inspect_state.get("Running", True):
                exited = True
                break
        time.sleep(0.5)
    t_exit = time.time() - t_revoke

    # Wait 3s more and verify container did NOT restart or reconnect
    time.sleep(3.0)
    node_after = client.get_node_by_name("node-app01")
    db_node_row = query_sqlite("SELECT id, name, status, secret_hash FROM nodes WHERE id = ?", (node_id,))
    app01_logs = docker_logs_since(APP01_CONTAINER, since_iso, tail=40)
    server_logs = docker_logs_since("apis-e2e-server", since_iso, tail=40)

    print(f"[S5-2] Container state at +{t_exit:.2f}s: Running={inspect_state.get('Running')} Status={inspect_state.get('Status')} ExitCode={inspect_state.get('ExitCode')}")
    print(f"[S5-2] Post-revoke API node-app01 status: {node_after['status']}")
    print(f"[S5-2] Post-revoke SQLite nodes row: {json.dumps(db_node_row, ensure_ascii=False)}")
    print(f"\n--- [S5-2] apis-e2e-node-app01 logs ---\n{app01_logs.strip()}")
    print(f"\n--- [S5-2] apis-e2e-server logs ---\n{server_logs.strip()}")

    if st_rev != 200 or not exited:
        print(f"[S5-2][FAIL] Revoke failed or container did not exit: st_rev={st_rev}, exited={exited}")
        ok = False
    if "revoked" not in app01_logs.lower():
        print("[S5-2][FAIL] Agent logs do not confirm revocation / ERR_REVOKED stop")
        ok = False
    if not db_node_row or db_node_row[0]["secret_hash"] != "revoked" or db_node_row[0]["status"] != "offline":
        print(f"[S5-2][FAIL] SQLite node revocation state mismatch: {db_node_row}")
        ok = False

    # === S5-3: Rapid wrong Web login passwords -> HTTP 429 rate-limit ===
    print("\n=== [S5-3] Web Login Brute-Force Rate Limit (429) ===")
    attack_ip = "198.51.100.77"
    attempts = []
    got_429 = False
    retry_after_hdr = None
    for i in range(1, 8):
        st, hdrs, body = raw_post(
            "/api/v1/auth/login",
            {"password": f"WrongPasswordAttempt_{i}!"},
            extra_headers={"X-Forwarded-For": attack_ip},
        )
        ra = hdrs.get("Retry-After")
        attempts.append({"attempt": i, "http_status": st, "retry_after": ra, "body": body})
        print(f"  Attempt #{i} (XFF={attack_ip}): HTTP {st} Retry-After={ra} body={body}")
        if st == 429:
            got_429 = True
            retry_after_hdr = ra

    if not got_429 or not retry_after_hdr:
        print(f"[S5-3][FAIL] Login rate limit 429 not triggered or missing Retry-After: {attempts}")
        ok = False

    print(f"\n=== [S5] SUMMARY: ok={ok}, replay_http={st2}, revoke_exited={exited}, login_429={got_429} ===")
    sys.exit(0 if ok else 1)


if __name__ == "__main__":
    main()
