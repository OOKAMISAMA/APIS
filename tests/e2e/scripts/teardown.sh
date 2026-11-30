#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
E2E_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"
PURGE="${1:-}"

if docker compose version >/dev/null 2>&1; then
    if [[ "$PURGE" == "--purge" ]]; then
        (cd "$E2E_DIR" && docker compose down -v --remove-orphans)
    else
        (cd "$E2E_DIR" && docker compose down --remove-orphans)
    fi
else
    docker rm -f \
        apis-e2e-node-db01 \
        apis-e2e-node-gw01 \
        apis-e2e-node-app01 \
        apis-e2e-tls-proxy \
        apis-e2e-server >/dev/null 2>&1 || true
    docker network rm apis_e2e_net_isolated apis_e2e_net_edge >/dev/null 2>&1 || true
    if [[ "$PURGE" == "--purge" ]]; then
        docker volume rm apis_e2e_server_data apis_e2e_pgdata >/dev/null 2>&1 || true
    fi
fi

if [[ "$PURGE" == "--purge" ]]; then
    rm -rf "$E2E_DIR/runtime"
    echo "[teardown] removed containers, networks, volumes, and tests/e2e/runtime/"
else
    echo "[teardown] stopped and removed E2E containers and networks (pass --purge to wipe data/runtime)"
fi
