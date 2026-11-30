#!/usr/bin/env bash
set -euo pipefail

# Ensure app tier (node-app01) has a private DB VLAN interface on net_isolated (172.29.0.30)
# while node-db01 remains exclusively on net_isolated (internal: true).
if ! docker inspect apis-e2e-node-app01 --format '{{json .NetworkSettings.Networks}}' | grep -q 'apis_e2e_net_isolated'; then
    docker network connect --ip 172.29.0.30 apis_e2e_net_isolated apis-e2e-node-app01
fi

docker exec apis-e2e-node-app01 sh -c 'grep -q "node-db01" /etc/hosts || echo "172.29.0.20 node-db01" >> /etc/hosts'

# Inject explicit reject rule for node-app01 subnet (172.29.0.0/24) in node-db01 pg_hba.conf
docker exec -i apis-e2e-node-db01 sh -c 'cat > /etc/postgresql/pg_hba.conf && chown postgres:postgres /etc/postgresql/pg_hba.conf && chmod 600 /etc/postgresql/pg_hba.conf' <<'EOF'
# APIS E2E PostgreSQL Client Authentication Configuration (pg_hba.conf)
local   all             all                                     trust
host    all             all             127.0.0.1/32            scram-sha-256
host    all             all             ::1/128                 scram-sha-256

# Fault injected: reject node-app01 subnet (172.29.0.0/24)
host    appdb           appuser         172.29.0.0/24           reject
EOF

echo "=== Reloading PostgreSQL on node-db01 ==="
docker exec apis-e2e-node-db01 psql -U postgres -c "SELECT pg_reload_conf();"
docker exec apis-e2e-node-db01 psql -U postgres -c "SELECT line_number, type, database, user_name, address, netmask, auth_method FROM pg_hba_file_rules;"

echo "=== node-app01 network interfaces ==="
docker exec apis-e2e-node-app01 ip -4 -brief addr

echo "=== node-app01 psql test -> node-db01:5432 (expected failure) ==="
set +e
docker exec apis-e2e-node-app01 sh -c "PGPASSWORD='AppSecret123!' psql -h node-db01 -p 5432 -U appuser -d appdb -c 'SELECT * FROM health_check;'" 2>&1
PSQL_RC=$?
set -e
echo "psql exit code: $PSQL_RC"
