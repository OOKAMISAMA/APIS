#!/usr/bin/env bash
set -euo pipefail

CA_SRC="/etc/apis-e2e/ca.crt"
CONFIG_PATH="${APIS_AGENT_CONFIG:-/etc/apis-agent/config.yaml}"
HBA_DEST="/etc/postgresql/pg_hba.conf"

if [[ -f "$CA_SRC" ]]; then
    cp "$CA_SRC" /usr/local/share/ca-certificates/apis-e2e-ca.crt
    update-ca-certificates >/dev/null 2>&1 || true
    export SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt
fi

mkdir -p /etc/postgresql
if [[ ! -f "$HBA_DEST" ]]; then
    cp /etc/apis-e2e/pg_hba.conf "$HBA_DEST"
fi
chown postgres:postgres "$HBA_DEST"
chmod 600 "$HBA_DEST"

pg_pid=""
agent_pid=""

cleanup() {
    echo "[entrypoint-db] shutting down agent and postgresql..."
    if [[ -n "$agent_pid" ]] && kill -0 "$agent_pid" 2>/dev/null; then
        kill -TERM "$agent_pid" 2>/dev/null || true
    fi
    if [[ -n "$pg_pid" ]] && kill -0 "$pg_pid" 2>/dev/null; then
        kill -TERM "$pg_pid" 2>/dev/null || true
    fi
    wait || true
}
trap cleanup SIGTERM SIGINT

/usr/local/bin/docker-entrypoint.sh postgres \
    -c listen_addresses='*' \
    -c hba_file="$HBA_DEST" &
pg_pid=$!

echo "[entrypoint-db] waiting for PostgreSQL on 127.0.0.1:5432..."
for _ in $(seq 1 60); do
    if ! kill -0 "$pg_pid" 2>/dev/null; then
        echo "[entrypoint-db] ERROR: PostgreSQL exited unexpectedly during startup" >&2
        wait "$pg_pid"
        exit 1
    fi
    if pg_isready -h 127.0.0.1 -p 5432 -U postgres >/dev/null 2>&1; then
        break
    fi
    sleep 1
done

echo "[entrypoint-db] waiting for agent config at ${CONFIG_PATH}..."
for _ in $(seq 1 60); do
    if [[ -s "$CONFIG_PATH" ]]; then
        break
    fi
    sleep 1
done

if [[ ! -s "$CONFIG_PATH" ]]; then
    echo "[entrypoint-db] ERROR: config file ${CONFIG_PATH} not found or empty" >&2
    cleanup
    exit 1
fi

/usr/local/bin/apis-agent --config "$CONFIG_PATH" &
agent_pid=$!

# Keep container alive while both PostgreSQL and apis-agent are running.
while true; do
    if ! kill -0 "$pg_pid" 2>/dev/null; then
        echo "[entrypoint-db] PostgreSQL process exited" >&2
        cleanup
        exit 1
    fi
    if ! kill -0 "$agent_pid" 2>/dev/null; then
        wait "$agent_pid" || rc=$?
        echo "[entrypoint-db] apis-agent process exited (rc=${rc:-0})" >&2
        # Keep PostgreSQL alive only if desired; here exit non-zero so supervisor notices.
        cleanup
        exit "${rc:-1}"
    fi
    sleep 1
done
