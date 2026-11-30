#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
E2E_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"
CERT_DIR="$E2E_DIR/runtime/certs"
FORCE="${1:-}"

mkdir -p "$CERT_DIR"

if [[ "$FORCE" != "--force" && -s "$CERT_DIR/ca.crt" && -s "$CERT_DIR/server.crt" && -s "$CERT_DIR/server.key" ]]; then
    echo "[gen-certs] existing certificates found in $CERT_DIR (use --force to regenerate)"
    exit 0
fi

echo "[gen-certs] generating self-signed Root CA and TLS server certificates..."

cat > "$CERT_DIR/ca.cnf" <<'EOF'
[req]
distinguished_name = dn
x509_extensions = v3_ca
prompt = no

[dn]
C = CN
O = APIS E2E Test CA
CN = APIS E2E Root CA

[v3_ca]
subjectKeyIdentifier = hash
authorityKeyIdentifier = keyid:always,issuer
basicConstraints = critical, CA:true
keyUsage = critical, digitalSignature, cRLSign, keyCertSign
EOF

cat > "$CERT_DIR/server.cnf" <<'EOF'
[req]
distinguished_name = dn
req_extensions = v3_req
prompt = no

[dn]
C = CN
O = APIS E2E Proxy
CN = apis.local

[v3_req]
basicConstraints = CA:FALSE
keyUsage = critical, digitalSignature, keyEncipherment
extendedKeyUsage = serverAuth
subjectAltName = @alt_names

[alt_names]
DNS.1 = apis.local
DNS.2 = apis-nowss.local
DNS.3 = tls-proxy
IP.1  = 172.28.0.10
EOF

openssl req -x509 -newkey rsa:2048 -nodes -sha256 -days 365 \
    -keyout "$CERT_DIR/ca.key" \
    -out "$CERT_DIR/ca.crt" \
    -config "$CERT_DIR/ca.cnf" >/dev/null 2>&1

openssl req -newkey rsa:2048 -nodes -sha256 \
    -keyout "$CERT_DIR/server.key" \
    -out "$CERT_DIR/server.csr" \
    -config "$CERT_DIR/server.cnf" >/dev/null 2>&1

openssl x509 -req -sha256 -days 365 \
    -in "$CERT_DIR/server.csr" \
    -CA "$CERT_DIR/ca.crt" \
    -CAkey "$CERT_DIR/ca.key" \
    -CAcreateserial \
    -out "$CERT_DIR/server.crt" \
    -extensions v3_req \
    -extfile "$CERT_DIR/server.cnf" >/dev/null 2>&1

chmod 644 "$CERT_DIR/ca.crt" "$CERT_DIR/server.crt"
chmod 600 "$CERT_DIR/ca.key" "$CERT_DIR/server.key"
rm -f "$CERT_DIR/server.csr" "$CERT_DIR/ca.srl" "$CERT_DIR/ca.cnf" "$CERT_DIR/server.cnf"

echo "[gen-certs] done: $CERT_DIR/ca.crt, server.crt, server.key"
openssl x509 -in "$CERT_DIR/server.crt" -noout -subject -ext subjectAltName
