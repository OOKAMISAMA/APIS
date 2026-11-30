#!/usr/bin/env bash
set -euo pipefail

ADMIN_PASSWORD="${APIS_E2E_ADMIN_PASSWORD:-ApisE2EAdmin!2026}"
SERVER_HTTP="http://127.0.0.1:18080"
FAILURES=0

pass() {
    echo "[PASS] $1"
}

fail() {
    echo "[FAIL] $1" >&2
    FAILURES=$((FAILURES + 1))
}

echo "=== APIS T4.1 Real Isolated Topology Verification ==="

# 1. Verify Docker net_isolated has Internal=true
IS_INTERNAL="$(docker network inspect apis_e2e_net_isolated --format '{{.Internal}}')"
if [[ "$IS_INTERNAL" == "true" ]]; then
    pass "Docker network apis_e2e_net_isolated has Internal=true"
else
    fail "Docker network apis_e2e_net_isolated Internal=$IS_INTERNAL (expected true)"
fi

# 2. Verify node-db01 is attached ONLY to net_isolated
DB_NETS="$(docker inspect apis-e2e-node-db01 --format '{{range $k, $v := .NetworkSettings.Networks}}{{$k}} {{end}}')"
if [[ "$DB_NETS" == "apis_e2e_net_isolated " ]]; then
    pass "node-db01 attached exclusively to apis_e2e_net_isolated"
else
    fail "node-db01 unexpected networks: '$DB_NETS'"
fi

# 3. Verify node-db01 CANNOT ping external internet
if docker exec apis-e2e-node-db01 ping -c 1 -W 2 1.1.1.1 >/dev/null 2>&1; then
    fail "node-db01 was able to ping external IP 1.1.1.1!"
else
    pass "node-db01 blocked from pinging external IP 1.1.1.1"
fi

# 4. Verify node-db01 CANNOT curl external internet
if docker exec apis-e2e-node-db01 curl -sf --max-time 3 https://example.com >/dev/null 2>&1; then
    fail "node-db01 was able to curl https://example.com!"
else
    pass "node-db01 blocked from curling external https://example.com"
fi

# 5. Verify node-db01 CANNOT reach apis-server directly (172.28.0.20:8080)
if docker exec apis-e2e-node-db01 nc -z -w 2 172.28.0.20 8080 >/dev/null 2>&1; then
    fail "node-db01 reached apis-server directly at 172.28.0.20:8080!"
else
    pass "node-db01 cannot reach apis-server directly (172.28.0.20:8080)"
fi

# 6. Verify node-db01 CANNOT reach tls-proxy directly (172.28.0.10:443)
if docker exec apis-e2e-node-db01 nc -z -w 2 172.28.0.10 443 >/dev/null 2>&1; then
    fail "node-db01 reached tls-proxy directly at 172.28.0.10:443!"
else
    pass "node-db01 cannot reach tls-proxy directly (172.28.0.10:443)"
fi

# 7. Verify node-db01 CAN reach node-gw01 relay port (172.29.0.10:9443)
if docker exec apis-e2e-node-db01 nc -z -w 3 172.29.0.10 9443 >/dev/null 2>&1; then
    pass "node-db01 successfully reached relay node-gw01 at 172.29.0.10:9443"
else
    fail "node-db01 could NOT reach relay node-gw01 at 172.29.0.10:9443"
fi

# 8. Verify end-to-end TLS blind pass-through from node-db01 -> node-gw01:9443 -> tls-proxy:443
TLS_OUT="$(docker exec apis-e2e-node-db01 sh -c 'echo | openssl s_client -connect 172.29.0.10:9443 -servername apis.local -CAfile /etc/ssl/certs/ca-certificates.crt 2>&1' || true)"
if echo "$TLS_OUT" | grep -q "Verify return code: 0 (ok)"; then
    pass "node-db01 end-to-end TLS via node-gw01:9443 verified (SNI=apis.local, Verify return code: 0)"
else
    fail "node-db01 end-to-end TLS verification failed: $(echo "$TLS_OUT" | grep -E 'Verify|error' | head -n 5)"
fi

# 9. Verify node-gw01 relay binds ONLY internal IP 172.29.0.10:9443 (never 0.0.0.0)
GW_LISTEN="$(docker exec apis-e2e-node-gw01 ss -tlnH)"
if echo "$GW_LISTEN" | grep -q "172.29.0.10:9443" && ! echo "$GW_LISTEN" | grep -Eq '(0\.0\.0\.0|\*|\[::\]):9443'; then
    pass "node-gw01 relay strictly bound to internal IP 172.29.0.10:9443 (not wildcard)"
else
    fail "node-gw01 unexpected listening sockets: $GW_LISTEN"
fi

# 10. Verify tls-proxy dual entrypoints (apis.local vs apis-nowss.local)
if docker exec apis-e2e-node-app01 curl -sf https://apis.local/api/v1/health | grep -q '"ok"'; then
    pass "node-app01 trusts CA and reaches https://apis.local/api/v1/health"
else
    fail "node-app01 failed https://apis.local/api/v1/health"
fi

if docker exec apis-e2e-node-app01 curl -sf https://apis-nowss.local/api/v1/health | grep -q '"ok"'; then
    pass "node-app01 reaches https://apis-nowss.local/api/v1/health"
else
    fail "node-app01 failed https://apis-nowss.local/api/v1/health"
fi

NOWSS_CODE="$(docker exec apis-e2e-node-app01 curl -s -o /dev/null -w '%{http_code}' \
    -H 'Connection: Upgrade' \
    -H 'Upgrade: websocket' \
    -H 'Sec-WebSocket-Version: 13' \
    -H 'Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==' \
    https://apis-nowss.local/api/v1/agent/ws || true)"
if [[ "$NOWSS_CODE" != "101" && -n "$NOWSS_CODE" && "$NOWSS_CODE" != "000" ]]; then
    pass "https://apis-nowss.local strips Upgrade/Connection headers (HTTP $NOWSS_CODE != 101)"
else
    fail "https://apis-nowss.local unexpected WebSocket upgrade HTTP code: '$NOWSS_CODE'"
fi

# 11. Verify PostgreSQL 5432 + appuser local access + pg_hba.conf remote rejection ready
if docker exec apis-e2e-node-db01 sh -c "PGPASSWORD='AppSecret123!' psql -h 127.0.0.1 -U appuser -d appdb -tAc 'SELECT status FROM health_check LIMIT 1;'" | grep -qx "ready"; then
    pass "node-db01 PostgreSQL 5432 healthy & local appuser query succeeded"
else
    fail "node-db01 PostgreSQL local appuser check failed"
fi

PG_REMOTE_ERR="$(docker exec apis-e2e-node-gw01 sh -c "PGPASSWORD='AppSecret123!' psql -h 172.29.0.20 -p 5432 -U appuser -d appdb -c 'SELECT 1;'" 2>&1 || true)"
if echo "$PG_REMOTE_ERR" | grep -qi "pg_hba.conf"; then
    pass "node-gw01 -> node-db01:5432 reproduces pg_hba.conf rejection as expected for T4.1"
else
    fail "unexpected node-gw01 -> node-db01:5432 psql output: $PG_REMOTE_ERR"
fi

# 12. Verify all 3 nodes online & relay topology recorded in apis-server
TOKEN="$(curl -sf -X POST "$SERVER_HTTP/api/v1/auth/login" \
    -H 'Content-Type: application/json' \
    -d "{\"password\":\"$ADMIN_PASSWORD\"}" | jq -r '.token')"
NODES_JSON="$(curl -sf -H "Authorization: Bearer $TOKEN" "$SERVER_HTTP/api/v1/nodes")"

APP01_STATUS="$(echo "$NODES_JSON" | jq -r '(.nodes // .)[] | select(.name=="node-app01") | .status')"
GW01_ID="$(echo "$NODES_JSON" | jq -r '(.nodes // .)[] | select(.name=="node-gw01") | .id')"
GW01_STATUS="$(echo "$NODES_JSON" | jq -r '(.nodes // .)[] | select(.name=="node-gw01") | .status')"
GW01_LISTEN="$(echo "$NODES_JSON" | jq -r '(.nodes // .)[] | select(.name=="node-gw01") | .relay_listen_addr')"
DB01_STATUS="$(echo "$NODES_JSON" | jq -r '(.nodes // .)[] | select(.name=="node-db01") | .status')"
DB01_MODE="$(echo "$NODES_JSON" | jq -r '(.nodes // .)[] | select(.name=="node-db01") | .connect_mode')"
DB01_VIA="$(echo "$NODES_JSON" | jq -r '(.nodes // .)[] | select(.name=="node-db01") | .via_relay_node_id')"

if [[ "$APP01_STATUS" == "online" && "$GW01_STATUS" == "online" && "$DB01_STATUS" == "online" && "$GW01_LISTEN" == "172.29.0.10:9443" && "$DB01_MODE" == "relay" && "$DB01_VIA" == "$GW01_ID" ]]; then
    pass "apis-server reports all 3 nodes online with valid relay topology (node-db01 -> $GW01_ID)"
else
    fail "unexpected apis-server node topology: app01=$APP01_STATUS gw01=$GW01_STATUS($GW01_LISTEN) db01=$DB01_STATUS($DB01_MODE via $DB01_VIA)"
fi

echo "-----------------------------------------------------"
if [[ "$FAILURES" -eq 0 ]]; then
    echo "ALL 12 ISOLATION & TOPOLOGY CHECKS PASSED!"
    exit 0
else
    echo "FAILED: $FAILURES check(s) did not pass." >&2
    exit 1
fi
