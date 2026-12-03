#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
E2E_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"
REPO_ROOT="$(cd "$E2E_DIR/../.." && pwd)"
RUNTIME_DIR="$E2E_DIR/runtime"

ADMIN_PASSWORD="${APIS_E2E_ADMIN_PASSWORD:-ApisE2EAdmin!2026}"
MASTER_KEY="${APIS_E2E_MASTER_KEY:-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef}"
PG_PASSWORD="${APIS_E2E_PG_PASSWORD:-PostgresAdmin!2026}"
SERVER_HTTP="http://127.0.0.1:18080"

NET_EDGE="apis_e2e_net_edge"
NET_ISOLATED="apis_e2e_net_isolated"
VOL_SERVER_DATA="apis_e2e_server_data"
VOL_PGDATA="apis_e2e_pgdata"

USE_COMPOSE="0"
if docker compose version >/dev/null 2>&1; then
    USE_COMPOSE="1"
fi

echo "[bootstrap] E2E_DIR=$E2E_DIR (compose_plugin=$USE_COMPOSE)"

mkdir -p \
    "$RUNTIME_DIR/bin" \
    "$RUNTIME_DIR/web-dist" \
    "$RUNTIME_DIR/certs" \
    "$RUNTIME_DIR/nodes/node-app01" \
    "$RUNTIME_DIR/nodes/node-gw01" \
    "$RUNTIME_DIR/nodes/node-db01"

# 1. Ensure static Linux amd64 binaries & built frontend assets exist in runtime/
if [[ ! -s "$RUNTIME_DIR/bin/apis-server" || ! -s "$RUNTIME_DIR/bin/apis-agent" || "${REBUILD_BINS:-0}" == "1" ]]; then
    GO_BIN=""
    if command -v go >/dev/null 2>&1; then
        GO_BIN="go"
    elif command -v go.exe >/dev/null 2>&1; then
        GO_BIN="go.exe"
    fi
    if [[ -z "$GO_BIN" ]]; then
        echo "[bootstrap] ERROR: missing runtime/bin binaries and no go/go.exe found in PATH" >&2
        exit 1
    fi
    echo "[bootstrap] cross-compiling static Linux amd64 binaries using $GO_BIN..."
    (
        cd "$REPO_ROOT"
        CGO_ENABLED=0 GOOS=linux GOARCH=amd64 "$GO_BIN" build -o tests/e2e/runtime/bin/apis-server ./cmd/server
        CGO_ENABLED=0 GOOS=linux GOARCH=amd64 "$GO_BIN" build -o tests/e2e/runtime/bin/apis-agent ./cmd/agent
    )
fi
chmod +x "$RUNTIME_DIR/bin/apis-server" "$RUNTIME_DIR/bin/apis-agent"

if [[ ! -f "$REPO_ROOT/web/dist/index.html" ]]; then
    echo "[bootstrap] ERROR: $REPO_ROOT/web/dist/index.html not found; run 'npm run build' in web/ first" >&2
    exit 1
fi
rm -rf "$RUNTIME_DIR/web-dist"
cp -a "$REPO_ROOT/web/dist" "$RUNTIME_DIR/web-dist"

# 2. Generate self-signed CA + server cert
bash "$SCRIPT_DIR/gen-certs.sh"

# 3. Start apis-server + tls-proxy
start_core_services() {
    if [[ "$USE_COMPOSE" == "1" ]]; then
        (cd "$E2E_DIR" && docker compose build apis-server node-app01 node-gw01 node-db01)
        (cd "$E2E_DIR" && docker compose up -d apis-server tls-proxy)
        return
    fi

    echo "[bootstrap] building E2E images with native docker CLI..."
    docker build -t apis-e2e-server:local -f "$E2E_DIR/Dockerfile.server" "$E2E_DIR"
    docker build -t apis-e2e-agent:local -f "$E2E_DIR/Dockerfile.agent" "$E2E_DIR"
    docker build -t apis-e2e-db:local -f "$E2E_DIR/Dockerfile.db" "$E2E_DIR"

    if ! docker network inspect "$NET_EDGE" >/dev/null 2>&1; then
        docker network create --driver bridge --subnet 172.28.0.0/24 --gateway 172.28.0.1 "$NET_EDGE"
    fi
    if ! docker network inspect "$NET_ISOLATED" >/dev/null 2>&1; then
        docker network create --driver bridge --internal --subnet 172.29.0.0/24 --gateway 172.29.0.1 "$NET_ISOLATED"
    fi
    docker volume create "$VOL_SERVER_DATA" >/dev/null
    docker volume create "$VOL_PGDATA" >/dev/null

    docker rm -f apis-e2e-server apis-e2e-tls-proxy >/dev/null 2>&1 || true

    docker run -d \
        --name apis-e2e-server \
        --hostname apis-server \
        --network "$NET_EDGE" \
        --ip 172.28.0.20 \
        -p 127.0.0.1:18080:8080 \
        -e APIS_LISTEN_ADDR=:8080 \
        -e APIS_DB_PATH=/data/apis.db \
        -e APIS_WEB_DIR=/app/web/dist \
        -e "APIS_INITIAL_ADMIN_PASSWORD=$ADMIN_PASSWORD" \
        -e "APIS_MASTER_KEY=$MASTER_KEY" \
        -e APIS_DEFAULT_SERVER_ADDR=tls-proxy:443 \
        -e APIS_DEFAULT_SERVER_URL=wss://apis.local/api/v1/agent/ws \
        -e APIS_TRUST_PROXY_HEADERS=true \
        -e APIS_COOKIE_SECURE=false \
        -e APIS_HEARTBEAT_POLL_INTERVAL=3s \
        -e APIS_LOG_LEVEL=info \
        -v "${VOL_SERVER_DATA}:/data" \
        apis-e2e-server:local >/dev/null

    docker run -d \
        --name apis-e2e-tls-proxy \
        --hostname tls-proxy \
        --network "$NET_EDGE" \
        --ip 172.28.0.10 \
        --network-alias tls-proxy \
        --network-alias apis.local \
        --network-alias apis-nowss.local \
        -v "$E2E_DIR/proxy/nginx.conf:/etc/nginx/nginx.conf:ro" \
        -v "$RUNTIME_DIR/certs:/etc/nginx/certs:ro" \
        nginx:1.27-alpine >/dev/null
}

start_core_services

echo "[bootstrap] waiting for apis-server health at $SERVER_HTTP/api/v1/health..."
for i in $(seq 1 30); do
    if curl -sf "$SERVER_HTTP/api/v1/health" | grep -q '"ok"'; then
        break
    fi
    if [[ "$i" == "30" ]]; then
        echo "[bootstrap] ERROR: apis-server did not become healthy" >&2
        docker logs apis-e2e-server || true
        exit 1
    fi
    sleep 1
done

# 4. Login via real API & provision node configs
echo "[bootstrap] logging in as admin..."
LOGIN_RESP="$(curl -sf -X POST "$SERVER_HTTP/api/v1/auth/login" \
    -H 'Content-Type: application/json' \
    -d "{\"password\":\"$ADMIN_PASSWORD\"}")"
TOKEN="$(echo "$LOGIN_RESP" | jq -r '.token')"
if [[ -z "$TOKEN" || "$TOKEN" == "null" ]]; then
    echo "[bootstrap] ERROR: admin login failed: $LOGIN_RESP" >&2
    exit 1
fi

EXISTING_NODES="$(curl -sf -H "Authorization: Bearer $TOKEN" "$SERVER_HTTP/api/v1/nodes")"

find_node_id() {
    local name="$1"
    echo "$EXISTING_NODES" | jq -r --arg n "$name" '(.nodes // .) | map(select(.name == $n)) | .[0].id // empty'
}

# 4a. Provision node-app01 via online one-time register_token flow
APP01_CFG="$RUNTIME_DIR/nodes/node-app01/config.yaml"
if [[ ! -s "$APP01_CFG" || -z "$(find_node_id node-app01)" ]]; then
    echo "[bootstrap] registering node-app01 via one-time register_token..."
    TOK_RESP="$(curl -sf -X POST "$SERVER_HTTP/api/v1/register-tokens" -H "Authorization: Bearer $TOKEN")"
    REG_TOK="$(echo "$TOK_RESP" | jq -r '.register_token')"
    REG_RESP="$(curl -sf -X POST "$SERVER_HTTP/api/v1/agent/register" \
        -H 'Content-Type: application/json' \
        -d "{\"register_token\":\"$REG_TOK\",\"name\":\"node-app01\",\"hostname\":\"node-app01\",\"os_info\":\"Alpine Linux\",\"arch\":\"amd64\",\"internal_ip\":\"172.28.0.30\",\"connect_mode\":\"direct\"}")"
    APP01_ID="$(echo "$REG_RESP" | jq -r '.node_id')"
    APP01_SECRET="$(echo "$REG_RESP" | jq -r '.node_secret')"
    APP01_PUB_KEYS_YAML="$(echo "$REG_RESP" | jq -r '(.server_public_keys // (if .server_public_key then [.server_public_key] else [] end)) | map("    - \"" + . + "\"") | join("\n")')"
    if [[ -z "$APP01_PUB_KEYS_YAML" ]]; then
        echo "[bootstrap] ERROR: /api/v1/agent/register response missing server_public_keys: $REG_RESP" >&2
        exit 1
    fi
    cat > "$APP01_CFG" <<EOF
server:
  addr: "tls-proxy:443"
  url: "wss://apis.local/api/v1/agent/ws"

auth:
  node_id: "${APP01_ID}"
  node_secret: "${APP01_SECRET}"
  server_public_key:
${APP01_PUB_KEYS_YAML}

agent:
  internal_ip: "172.28.0.30"
EOF
    chmod 600 "$APP01_CFG" || true
    echo "[bootstrap] node-app01 registered: id=$APP01_ID"
fi

# 4b. Provision node-gw01 via offline relay-enabled node API
GW01_CFG="$RUNTIME_DIR/nodes/node-gw01/config.yaml"
GW01_ID="$(find_node_id node-gw01)"
if [[ ! -s "$GW01_CFG" || -z "$GW01_ID" ]]; then
    echo "[bootstrap] creating node-gw01 (relay enabled on 172.29.0.10:9443 -> tls-proxy:443)..."
    GW_RESP="$(curl -sf -X POST "$SERVER_HTTP/api/v1/nodes/offline" \
        -H "Authorization: Bearer $TOKEN" \
        -H 'Content-Type: application/json' \
        -d '{
            "name": "node-gw01",
            "server_addr": "tls-proxy:443",
            "server_url": "wss://apis.local/api/v1/agent/ws",
            "connect_mode": "direct",
            "relay_enabled": true,
            "relay_listen_addr": "172.29.0.10:9443",
            "relay_max_connections": 32,
            "tags": ["e2e", "relay", "gateway"],
            "node_context": "Dual-homed relay gateway bridging net_edge (172.28.0.40) and isolated DB subnet net_isolated (172.29.0.10)."
        }')"
    GW01_ID="$(echo "$GW_RESP" | jq -r '.node_id')"
    echo "$GW_RESP" | jq -r '.config_yaml' > "$GW01_CFG"
    chmod 600 "$GW01_CFG" || true
    echo "[bootstrap] node-gw01 created: id=$GW01_ID"
fi

# 4c. Provision node-db01 via offline relay-downstream node API
DB01_CFG="$RUNTIME_DIR/nodes/node-db01/config.yaml"
DB01_ID="$(find_node_id node-db01)"
if [[ ! -s "$DB01_CFG" || -z "$DB01_ID" ]]; then
    echo "[bootstrap] creating node-db01 (isolated PostgreSQL via node-gw01=$GW01_ID)..."
    DB_RESP="$(curl -sf -X POST "$SERVER_HTTP/api/v1/nodes/offline" \
        -H "Authorization: Bearer $TOKEN" \
        -H 'Content-Type: application/json' \
        -d "{
            \"name\": \"node-db01\",
            \"server_addr\": \"tls-proxy:443\",
            \"server_url\": \"wss://apis.local/api/v1/agent/ws\",
            \"connect_mode\": \"relay\",
            \"via_relay_node_id\": \"${GW01_ID}\",
            \"via_relay_addr\": \"172.29.0.10:9443\",
            \"tags\": [\"e2e\", \"database\", \"isolated\"],
            \"node_context\": \"Isolated PostgreSQL 16 server on net_isolated (172.29.0.20:5432). Database: appdb, user: appuser. pg_hba.conf at /etc/postgresql/pg_hba.conf.\"
        }")"
    DB01_ID="$(echo "$DB_RESP" | jq -r '.node_id')"
    echo "$DB_RESP" | jq -r '.config_yaml' > "$DB01_CFG"
    chmod 600 "$DB01_CFG" || true
    echo "[bootstrap] node-db01 created: id=$DB01_ID"
fi

# 5. Start all 3 managed agent containers
start_agent_containers() {
    if [[ "$USE_COMPOSE" == "1" ]]; then
        (cd "$E2E_DIR" && docker compose up -d node-app01 node-gw01 node-db01)
        return
    fi

    docker rm -f apis-e2e-node-app01 apis-e2e-node-gw01 apis-e2e-node-db01 >/dev/null 2>&1 || true

    docker run -d \
        --name apis-e2e-node-app01 \
        --hostname node-app01 \
        --network "$NET_EDGE" \
        --ip 172.28.0.30 \
        -v "$RUNTIME_DIR/certs/ca.crt:/etc/apis-e2e/ca.crt:ro" \
        -v "$RUNTIME_DIR/nodes/node-app01:/etc/apis-agent:ro" \
        apis-e2e-agent:local >/dev/null

    # Use create -> network connect -> start so both NICs exist before relay binds 172.29.0.10:9443.
    docker create \
        --name apis-e2e-node-gw01 \
        --hostname node-gw01 \
        --network "$NET_EDGE" \
        --ip 172.28.0.40 \
        -v "$RUNTIME_DIR/certs/ca.crt:/etc/apis-e2e/ca.crt:ro" \
        -v "$RUNTIME_DIR/nodes/node-gw01:/etc/apis-agent:ro" \
        apis-e2e-agent:local >/dev/null
    docker network connect --ip 172.29.0.10 "$NET_ISOLATED" apis-e2e-node-gw01
    docker start apis-e2e-node-gw01 >/dev/null

    docker run -d \
        --name apis-e2e-node-db01 \
        --hostname node-db01 \
        --network "$NET_ISOLATED" \
        --ip 172.29.0.20 \
        -e "POSTGRES_PASSWORD=$PG_PASSWORD" \
        -e POSTGRES_DB=postgres \
        -v "$RUNTIME_DIR/certs/ca.crt:/etc/apis-e2e/ca.crt:ro" \
        -v "$RUNTIME_DIR/nodes/node-db01:/etc/apis-agent:ro" \
        -v "${VOL_PGDATA}:/var/lib/postgresql/data" \
        apis-e2e-db:local >/dev/null
}

start_agent_containers

echo "[bootstrap] waiting for all 3 nodes (node-app01, node-gw01, node-db01) to report online..."
for i in $(seq 1 45); do
    NODES_JSON="$(curl -sf -H "Authorization: Bearer $TOKEN" "$SERVER_HTTP/api/v1/nodes")"
    ONLINE_CNT="$(echo "$NODES_JSON" | jq '[(.nodes // .)[] | select((.name == "node-app01" or .name == "node-gw01" or .name == "node-db01") and .status == "online")] | length')"
    if [[ "$ONLINE_CNT" == "3" ]]; then
        echo "[bootstrap] SUCCESS: all 3 nodes are online!"
        echo "$NODES_JSON" | jq '(.nodes // .) | map({id, name, status, connect_mode, via_relay_node_id, relay_listen_addr, internal_ip})'
        echo "[bootstrap] Web UI available at: $SERVER_HTTP (admin password: $ADMIN_PASSWORD)"
        exit 0
    fi
    sleep 1
done

echo "[bootstrap] ERROR: timed out waiting for all 3 nodes to come online" >&2
curl -sf -H "Authorization: Bearer $TOKEN" "$SERVER_HTTP/api/v1/nodes" | jq . || true
echo "--- node-app01 logs ---"
docker logs --tail 30 apis-e2e-node-app01 || true
echo "--- node-gw01 logs ---"
docker logs --tail 30 apis-e2e-node-gw01 || true
echo "--- node-db01 logs ---"
docker logs --tail 40 apis-e2e-node-db01 || true
exit 1
