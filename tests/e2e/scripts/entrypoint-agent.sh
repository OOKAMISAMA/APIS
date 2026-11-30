#!/usr/bin/env bash
set -euo pipefail

CA_SRC="/etc/apis-e2e/ca.crt"
CONFIG_PATH="${APIS_AGENT_CONFIG:-/etc/apis-agent/config.yaml}"

if [[ -f "$CA_SRC" ]]; then
    cp "$CA_SRC" /usr/local/share/ca-certificates/apis-e2e-ca.crt
    update-ca-certificates >/dev/null 2>&1 || true
    export SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt
fi

echo "[entrypoint-agent] waiting for config at ${CONFIG_PATH}..."
for _ in $(seq 1 60); do
    if [[ -s "$CONFIG_PATH" ]]; then
        break
    fi
    sleep 1
done

if [[ ! -s "$CONFIG_PATH" ]]; then
    echo "[entrypoint-agent] ERROR: config file ${CONFIG_PATH} not found or empty" >&2
    exit 1
fi

# If relay listen_addr is configured, ensure the target interface IP is attached before binding.
relay_ip="$(awk '/listen_addr:/ { gsub(/["'\'']/, "", $2); split($2, a, ":"); print a[1]; exit }' "$CONFIG_PATH" || true)"
if [[ -n "$relay_ip" ]]; then
    for _ in $(seq 1 20); do
        if ip -4 addr show | grep -Fq "inet ${relay_ip}/"; then
            break
        fi
        sleep 0.5
    done
fi

exec /usr/local/bin/apis-agent --config "$CONFIG_PATH"
