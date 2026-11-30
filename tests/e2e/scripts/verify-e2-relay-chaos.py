#!/usr/bin/env python3
"""E2: Relay failure linkage and exponential-backoff auto-recovery test.

Verifies:
1. `docker kill apis-e2e-node-gw01`
2. Observe API + SQLite confirm `node-gw01` -> `offline` AND `node-db01` -> `relay_lost` (NOT `offline`).
3. `docker start apis-e2e-node-gw01`
4. Verify `node-db01` automatically recovers to `online` via exponential backoff.
"""

import json
import sys
import time

from t42_lib import (
    APISClient,
    SSESubscriber,
    docker_logs_since,
    query_sqlite,
    run_cmd,
    ts_iso,
)

GW_CONTAINER = "apis-e2e-node-gw01"
DB_CONTAINER = "apis-e2e-node-db01"


def main():
    since_iso = ts_iso()
    client = APISClient()
    client.login()

    gw = client.get_node_by_name("node-gw01")
    db = client.get_node_by_name("node-db01")
    gw_id, db_id = gw["id"], db["id"]
    print(f"[E2] Initial: node-gw01={gw['status']} ({gw_id}), node-db01={db['status']} ({db_id}, via={db.get('via_relay_node_id')})")
    assert gw["status"] == "online" and db["status"] == "online", "Both node-gw01 and node-db01 must start online"

    sse = SSESubscriber(client.token)
    sse.start()
    killed = False

    try:
        t_kill = time.time()
        print(f"[E2] Executing: docker kill {GW_CONTAINER}")
        run_cmd(["docker", "kill", GW_CONTAINER])
        killed = True

        # Wait until gw=offline and db=relay_lost (up to 55s to cover 45s heartbeat timeout if needed)
        settled = False
        deadline = t_kill + 55.0
        while time.time() < deadline:
            try:
                ev = sse.events.get(timeout=0.5)
                if ev["event"] == "node_status":
                    print(f"[E2] SSE +{ev['ts'] - t_kill:6.2f}s node_status: {json.dumps(ev['data'], ensure_ascii=False)}")
            except Exception:
                pass

            gw_now = client.get_node_by_name("node-gw01")
            db_now = client.get_node_by_name("node-db01")
            if gw_now["status"] == "offline" and db_now["status"] == "relay_lost":
                settled = True
                print(f"[E2] State settled at +{time.time() - t_kill:.2f}s: gw={gw_now['status']} db={db_now['status']}")
                break

        # Hold for 8 seconds while gw is down to verify db stays relay_lost (never flips to offline)
        # and to let node-db01 accumulate exponential backoff reconnect logs.
        print("[E2] Waiting 8s while node-gw01 is stopped to verify status stability & backoff retries...")
        hold_end = time.time() + 8.0
        while time.time() < hold_end:
            try:
                ev = sse.events.get(timeout=0.5)
                if ev["event"] == "node_status":
                    print(f"[E2] SSE +{ev['ts'] - t_kill:6.2f}s node_status: {json.dumps(ev['data'], ensure_ascii=False)}")
            except Exception:
                pass

        api_gw_down = client.get_node_by_name("node-gw01")
        api_db_down = client.get_node_by_name("node-db01")
        db_rows_down = query_sqlite(
            "SELECT id, name, status, connect_mode, via_relay_node_id FROM nodes WHERE name IN ('node-gw01', 'node-db01') ORDER BY name"
        )
        print("\n=== [E2] Down-state API Snapshot ===")
        print(json.dumps([
            {"name": api_gw_down["name"], "id": api_gw_down["id"], "status": api_gw_down["status"]},
            {"name": api_db_down["name"], "id": api_db_down["id"], "status": api_db_down["status"], "via_relay_node_id": api_db_down.get("via_relay_node_id")},
        ], indent=2, ensure_ascii=False))
        print("\n=== [E2] Down-state SQLite Snapshot ===")
        print(json.dumps(db_rows_down, indent=2, ensure_ascii=False))

        # Now start node-gw01 again
        t_start = time.time()
        print(f"\n[E2] Executing: docker start {GW_CONTAINER}")
        run_cmd(["docker", "start", GW_CONTAINER])
        killed = False

        gw_rec_t = None
        db_rec_t = None
        rec_deadline = t_start + 60.0
        while time.time() < rec_deadline:
            try:
                ev = sse.events.get(timeout=0.5)
                if ev["event"] == "node_status":
                    print(f"[E2] SSE (after start +{ev['ts'] - t_start:5.2f}s) node_status: {json.dumps(ev['data'], ensure_ascii=False)}")
            except Exception:
                pass

            gw_now = client.get_node_by_name("node-gw01")
            db_now = client.get_node_by_name("node-db01")
            if gw_now["status"] == "online" and gw_rec_t is None:
                gw_rec_t = time.time() - t_start
                print(f"[E2] node-gw01 recovered online in {gw_rec_t:.2f}s")
            if db_now["status"] == "online" and db_rec_t is None:
                db_rec_t = time.time() - t_start
                print(f"[E2] node-db01 recovered online in {db_rec_t:.2f}s")
            if gw_rec_t is not None and db_rec_t is not None:
                break

        api_gw_up = client.get_node_by_name("node-gw01")
        api_db_up = client.get_node_by_name("node-db01")
        db_rows_up = query_sqlite(
            "SELECT id, name, status, connect_mode, via_relay_node_id FROM nodes WHERE name IN ('node-gw01', 'node-db01') ORDER BY name"
        )
        print("\n=== [E2] Recovered API Snapshot ===")
        print(json.dumps([
            {"name": api_gw_up["name"], "id": api_gw_up["id"], "status": api_gw_up["status"]},
            {"name": api_db_up["name"], "id": api_db_up["id"], "status": api_db_up["status"]},
        ], indent=2, ensure_ascii=False))
        print("\n=== [E2] Recovered SQLite Snapshot ===")
        print(json.dumps(db_rows_up, indent=2, ensure_ascii=False))

        print("\n=== [E2] apis-e2e-server logs ===")
        print(docker_logs_since("apis-e2e-server", since_iso, tail=80))
        print("\n=== [E2] apis-e2e-node-db01 logs ===")
        print(docker_logs_since(DB_CONTAINER, since_iso, tail=80))

        # Evaluate assertions
        ok = True
        if not settled:
            print("[E2][FAIL] Did not reach gw=offline & db=relay_lost within timeout")
            ok = False
        if api_gw_down["status"] != "offline":
            print(f"[E2][FAIL] API down-state gw status={api_gw_down['status']} (expected offline)")
            ok = False
        if api_db_down["status"] != "relay_lost":
            print(f"[E2][FAIL] API down-state db status={api_db_down['status']} (expected relay_lost)")
            ok = False
        by_name_down = {r["name"]: r["status"] for r in db_rows_down}
        if by_name_down.get("node-gw01") != "offline" or by_name_down.get("node-db01") != "relay_lost":
            print(f"[E2][FAIL] SQLite down-state mismatch: {by_name_down}")
            ok = False
        by_name_up = {r["name"]: r["status"] for r in db_rows_up}
        if api_gw_up["status"] != "online" or api_db_up["status"] != "online" or by_name_up.get("node-gw01") != "online" or by_name_up.get("node-db01") != "online":
            print(f"[E2][FAIL] Recovery mismatch: api=({api_gw_up['status']},{api_db_up['status']}) sqlite={by_name_up}")
            ok = False

        print(f"\n=== [E2] SUMMARY: ok={ok}, gw_recover={gw_rec_t}, db_recover={db_rec_t} ===")
        sys.exit(0 if ok else 1)

    finally:
        if killed:
            run_cmd(["docker", "start", GW_CONTAINER], check=False)
        sse.stop()


if __name__ == "__main__":
    main()
