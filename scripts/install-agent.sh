#!/bin/sh
# APIS Managed Node Agent Installer & Uninstaller
# Supports Linux amd64 / arm64, SHA256SUMS verification, online one-time token registration,
# 0600 config hardening (/etc/apis-agent/config.yaml), and systemd service lifecycle.
set -eu

BIN_PATH="/usr/local/bin/apis-agent"
CONFIG_DIR="/etc/apis-agent"
CONFIG_PATH="${CONFIG_DIR}/config.yaml"
SERVICE_NAME="apis-agent"
SERVICE_PATH="/etc/systemd/system/${SERVICE_NAME}.service"

ACTION="install"
SERVER_URL=""
REGISTER_TOKEN=""
TARGET_ARCH=""
NODE_NAME=""
NODE_TAGS=""
DOWNLOAD_BASE=""
CA_FILE=""
SKIP_SYSTEMD="0"
TMP_DIR=""

log() {
  printf '[apis-install] %s\n' "$*"
}

err() {
  printf '[apis-install] ERROR: %s\n' "$*" >&2
}

die() {
  err "$*"
  exit 1
}

cleanup() {
  if [ -n "${TMP_DIR:-}" ] && [ -d "$TMP_DIR" ]; then
    rm -rf "$TMP_DIR"
  fi
}
trap cleanup EXIT INT TERM

usage() {
  cat <<'EOF'
Usage:
  install-agent.sh --server <URL> --token <TOKEN> [options]
  install-agent.sh --uninstall

Options:
  --server <URL>         APIS control server base URL (e.g. https://apis.example.com)
  --token <TOKEN>        One-time registration token issued from APIS Web UI
  --arch <amd64|arm64>   Target CPU architecture (auto-detected if omitted)
  --name <NAME>          Node display name (defaults to system hostname)
  --tags <t1,t2>         Optional comma-separated node tags
  --download-base <URL>  Override Agent binary & SHA256SUMS download base URL
  --ca-file <PATH>       Optional custom CA certificate PEM path for TLS verification
  --skip-systemd         Write binary and config without registering/starting systemd unit
  --uninstall            Stop service and remove apis-agent binary, unit, and config
  -h, --help             Show this help message
EOF
}

require_root() {
  if [ "$(id -u)" -ne 0 ]; then
    die "root privileges are required; re-run with sudo"
  fi
}

parse_args() {
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --uninstall)
        ACTION="uninstall"
        shift
        ;;
      --server)
        [ "$#" -ge 2 ] || die "--server requires a value"
        SERVER_URL="$2"
        shift 2
        ;;
      --server=*)
        SERVER_URL="${1#*=}"
        shift
        ;;
      --token)
        [ "$#" -ge 2 ] || die "--token requires a value"
        REGISTER_TOKEN="$2"
        shift 2
        ;;
      --token=*)
        REGISTER_TOKEN="${1#*=}"
        shift
        ;;
      --arch)
        [ "$#" -ge 2 ] || die "--arch requires a value"
        TARGET_ARCH="$2"
        shift 2
        ;;
      --arch=*)
        TARGET_ARCH="${1#*=}"
        shift
        ;;
      --name)
        [ "$#" -ge 2 ] || die "--name requires a value"
        NODE_NAME="$2"
        shift 2
        ;;
      --name=*)
        NODE_NAME="${1#*=}"
        shift
        ;;
      --tags)
        [ "$#" -ge 2 ] || die "--tags requires a value"
        NODE_TAGS="$2"
        shift 2
        ;;
      --tags=*)
        NODE_TAGS="${1#*=}"
        shift
        ;;
      --download-base)
        [ "$#" -ge 2 ] || die "--download-base requires a value"
        DOWNLOAD_BASE="$2"
        shift 2
        ;;
      --download-base=*)
        DOWNLOAD_BASE="${1#*=}"
        shift
        ;;
      --ca-file)
        [ "$#" -ge 2 ] || die "--ca-file requires a value"
        CA_FILE="$2"
        shift 2
        ;;
      --ca-file=*)
        CA_FILE="${1#*=}"
        shift
        ;;
      --skip-systemd)
        SKIP_SYSTEMD="1"
        shift
        ;;
      -h|--help)
        usage
        exit 0
        ;;
      *)
        die "unknown argument: $1 (use --help for usage)"
        ;;
    esac
  done
}

detect_arch() {
  os_name="$(uname -s)"
  if [ "$os_name" != "Linux" ]; then
    die "unsupported OS: ${os_name} (only Linux is supported)"
  fi

  if [ -n "$TARGET_ARCH" ]; then
    case "$TARGET_ARCH" in
      amd64|x86_64)
        TARGET_ARCH="amd64"
        ;;
      arm64|aarch64)
        TARGET_ARCH="arm64"
        ;;
      *)
        die "unsupported --arch value: ${TARGET_ARCH} (expected amd64 or arm64)"
        ;;
    esac
    return
  fi

  machine="$(uname -m)"
  case "$machine" in
    x86_64|amd64)
      TARGET_ARCH="amd64"
      ;;
    aarch64|arm64)
      TARGET_ARCH="arm64"
      ;;
    *)
      die "unsupported CPU architecture: ${machine} (supported: amd64, arm64)"
      ;;
  esac
}

curl_fetch() {
  if [ -n "$CA_FILE" ]; then
    curl --cacert "$CA_FILE" "$@"
  else
    curl "$@"
  fi
}

compute_sha256() {
  file_path="$1"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$file_path" | awk '{print tolower($1)}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$file_path" | awk '{print tolower($1)}'
  elif command -v openssl >/dev/null 2>&1; then
    openssl dgst -sha256 "$file_path" | awk '{print tolower($NF)}'
  else
    die "no SHA-256 verification tool found (install sha256sum, shasum, or openssl)"
  fi
}

lookup_expected_sha256() {
  sums_file="$1"
  target_name="$2"
  awk -v target="$target_name" '
    /^[ \t]*#/ || NF < 2 { next }
    {
      hash = tolower($1)
      fname = $2
      sub(/^\*/, "", fname)
      sub(/^.*\//, "", fname)
      if (fname == target && length(hash) == 64 && hash ~ /^[0-9a-f]+$/) {
        print hash
        exit 0
      }
    }
  ' "$sums_file"
}

json_escape() {
  printf '%s' "$1" | sed \
    -e 's/\\/\\\\/g' \
    -e 's/"/\\"/g' \
    -e 's/	/\\t/g' \
    | tr '\r\n' '  '
}

yaml_escape() {
  printf '%s' "$1" | sed \
    -e 's/\\/\\\\/g' \
    -e 's/"/\\"/g' \
    | tr '\r\n' '  '
}

build_tags_json() {
  raw="$1"
  if [ -z "$raw" ]; then
    printf ''
    return
  fi
  old_ifs="$IFS"
  IFS=','
  first=1
  out="["
  for item in $raw; do
    trimmed="$(printf '%s' "$item" | sed 's/^[[:space:]]*//;s/[[:space:]]*$//')"
    if [ -n "$trimmed" ]; then
      escaped="$(json_escape "$trimmed")"
      if [ "$first" -eq 1 ]; then
        out="${out}\"${escaped}\""
        first=0
      else
        out="${out},\"${escaped}\""
      fi
    fi
  done
  IFS="$old_ifs"
  out="${out}]"
  if [ "$first" -eq 1 ]; then
    printf ''
  else
    printf '%s' "$out"
  fi
}

extract_json_string() {
  json_body="$1"
  key="$2"
  printf '%s' "$json_body" \
    | tr -d '\r\n' \
    | sed -n "s/.*\"${key}\"[[:space:]]*:[[:space:]]*\"\([^\"]*\)\".*/\1/p"
}

detect_hostname() {
  if command -v hostname >/dev/null 2>&1; then
    hostname 2>/dev/null || uname -n
  else
    uname -n
  fi
}

detect_os_info() {
  pretty=""
  if [ -r /etc/os-release ]; then
    pretty="$(sed -n 's/^PRETTY_NAME=//p' /etc/os-release | head -n 1 | sed 's/^"//;s/"$//')"
  fi
  kernel="$(uname -r 2>/dev/null || true)"
  if [ -n "$pretty" ] && [ -n "$kernel" ]; then
    printf '%s (Linux %s)' "$pretty" "$kernel"
  elif [ -n "$pretty" ]; then
    printf '%s' "$pretty"
  else
    printf 'Linux %s' "$kernel"
  fi
}

detect_internal_ip() {
  if command -v ip >/dev/null 2>&1; then
    ip_out="$(ip -4 route get 1.1.1.1 2>/dev/null | awk '{for (i=1; i<=NF; i++) if ($i=="src") {print $(i+1); exit}}' || true)"
    if [ -n "$ip_out" ]; then
      printf '%s' "$ip_out"
      return
    fi
  fi
  if command -v hostname >/dev/null 2>&1; then
    hostname -I 2>/dev/null | awk '{print $1}' || true
  fi
}

derive_endpoints() {
  normalized="${SERVER_URL%/}"
  case "$normalized" in
    https://*)
      ws_scheme="wss"
      default_port="443"
      rest="${normalized#https://}"
      ;;
    http://*)
      ws_scheme="ws"
      default_port="80"
      rest="${normalized#http://}"
      ;;
    *)
      die "--server must start with https:// or http:// (got: ${SERVER_URL})"
      ;;
  esac

  hostport="${rest%%/*}"
  [ -n "$hostport" ] || die "invalid --server URL: ${SERVER_URL}"

  case "$hostport" in
    \[*\]:*)
      DERIVED_SERVER_ADDR="$hostport"
      ;;
    \[*\])
      DERIVED_SERVER_ADDR="${hostport}:${default_port}"
      ;;
    *:*)
      DERIVED_SERVER_ADDR="$hostport"
      ;;
    *)
      DERIVED_SERVER_ADDR="${hostport}:${default_port}"
      ;;
  esac

  DERIVED_SERVER_URL="${ws_scheme}://${hostport}/api/v1/agent/ws"
}

do_uninstall() {
  require_root
  log "Uninstalling ${SERVICE_NAME}..."

  if command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
    if systemctl list-unit-files "${SERVICE_NAME}.service" >/dev/null 2>&1; then
      systemctl stop "${SERVICE_NAME}" >/dev/null 2>&1 || true
      systemctl disable "${SERVICE_NAME}" >/dev/null 2>&1 || true
    fi
  fi

  if [ -f "$SERVICE_PATH" ]; then
    rm -f "$SERVICE_PATH"
    log "Removed ${SERVICE_PATH}"
  fi

  if command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
    systemctl daemon-reload >/dev/null 2>&1 || true
    systemctl reset-failed "${SERVICE_NAME}" >/dev/null 2>&1 || true
  fi

  if [ -f "$BIN_PATH" ]; then
    rm -f "$BIN_PATH"
    log "Removed ${BIN_PATH}"
  fi

  if [ -f "$CONFIG_PATH" ]; then
    rm -f "$CONFIG_PATH"
    log "Removed ${CONFIG_PATH}"
  fi

  if [ -d "$CONFIG_DIR" ]; then
    rmdir "$CONFIG_DIR" >/dev/null 2>&1 || rm -rf "$CONFIG_DIR"
    log "Removed ${CONFIG_DIR}"
  fi

  log "APIS Agent has been completely uninstalled."
}

do_install() {
  require_root
  command -v curl >/dev/null 2>&1 || die "curl is required but not found in PATH"

  [ -n "$SERVER_URL" ] || die "--server is required"
  [ -n "$REGISTER_TOKEN" ] || die "--token is required"
  if [ -n "$CA_FILE" ] && [ ! -r "$CA_FILE" ]; then
    die "--ca-file is not readable: ${CA_FILE}"
  fi

  SERVER_URL="${SERVER_URL%/}"
  derive_endpoints
  detect_arch

  if [ -z "$DOWNLOAD_BASE" ]; then
    DOWNLOAD_BASE="${SERVER_URL}/downloads"
  else
    DOWNLOAD_BASE="${DOWNLOAD_BASE%/}"
  fi

  BIN_NAME="apis-agent-linux-${TARGET_ARCH}"
  TMP_DIR="$(mktemp -d)"

  log "Detected architecture: linux/${TARGET_ARCH}"
  log "Downloading ${BIN_NAME} and SHA256SUMS from ${DOWNLOAD_BASE}..."

  curl_fetch -fsSL "${DOWNLOAD_BASE}/SHA256SUMS" -o "${TMP_DIR}/SHA256SUMS" \
    || die "failed to download ${DOWNLOAD_BASE}/SHA256SUMS"
  curl_fetch -fsSL "${DOWNLOAD_BASE}/${BIN_NAME}" -o "${TMP_DIR}/${BIN_NAME}" \
    || die "failed to download ${DOWNLOAD_BASE}/${BIN_NAME}"

  EXPECTED_SHA="$(lookup_expected_sha256 "${TMP_DIR}/SHA256SUMS" "$BIN_NAME")"
  [ -n "$EXPECTED_SHA" ] || die "SHA256SUMS does not contain a valid checksum entry for ${BIN_NAME}"

  ACTUAL_SHA="$(compute_sha256 "${TMP_DIR}/${BIN_NAME}")"
  if [ "$ACTUAL_SHA" != "$EXPECTED_SHA" ]; then
    die "SHA-256 verification failed for ${BIN_NAME}! expected=${EXPECTED_SHA} actual=${ACTUAL_SHA}"
  fi
  log "SHA-256 integrity verified (${ACTUAL_SHA})"

  # Stop existing service before replacing binary to avoid ETXTBSY.
  if [ "$SKIP_SYSTEMD" != "1" ] && command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
    if systemctl is-active --quiet "${SERVICE_NAME}" 2>/dev/null; then
      log "Stopping running ${SERVICE_NAME} service before upgrade..."
      systemctl stop "${SERVICE_NAME}" || true
    fi
  fi

  install -m 0755 "${TMP_DIR}/${BIN_NAME}" "$BIN_PATH"
  log "Installed binary to ${BIN_PATH}"

  HOST_NAME="$(detect_hostname)"
  if [ -z "$NODE_NAME" ]; then
    NODE_NAME="$HOST_NAME"
  fi
  OS_INFO="$(detect_os_info)"
  INTERNAL_IP="$(detect_internal_ip)"
  TAGS_JSON="$(build_tags_json "$NODE_TAGS")"

  REG_PAYLOAD="$(printf '{"register_token":"%s","name":"%s","hostname":"%s","os_info":"%s","arch":"%s","internal_ip":"%s","connect_mode":"direct"' \
    "$(json_escape "$REGISTER_TOKEN")" \
    "$(json_escape "$NODE_NAME")" \
    "$(json_escape "$HOST_NAME")" \
    "$(json_escape "$OS_INFO")" \
    "$(json_escape "$TARGET_ARCH")" \
    "$(json_escape "$INTERNAL_IP")")"
  if [ -n "$TAGS_JSON" ]; then
    REG_PAYLOAD="${REG_PAYLOAD},\"tags\":${TAGS_JSON}"
  fi
  REG_PAYLOAD="${REG_PAYLOAD}}"

  log "Registering node '${NODE_NAME}' with ${SERVER_URL}..."
  REG_OUT="${TMP_DIR}/register.out"
  HTTP_CODE="$(curl_fetch -sS -o "$REG_OUT" -w '%{http_code}' \
    -X POST \
    -H 'Content-Type: application/json' \
    -H 'Accept: application/json' \
    -d "$REG_PAYLOAD" \
    "${SERVER_URL}/api/v1/agent/register")" || die "registration request to ${SERVER_URL} failed"

  REG_BODY="$(cat "$REG_OUT")"
  if [ "$HTTP_CODE" != "200" ] && [ "$HTTP_CODE" != "201" ]; then
    ERR_MSG="$(extract_json_string "$REG_BODY" "error")"
    if [ -n "$ERR_MSG" ]; then
      die "registration rejected (HTTP ${HTTP_CODE}): ${ERR_MSG}"
    fi
    die "registration rejected (HTTP ${HTTP_CODE})"
  fi

  NODE_ID="$(extract_json_string "$REG_BODY" "node_id")"
  NODE_SECRET="$(extract_json_string "$REG_BODY" "node_secret")"
  [ -n "$NODE_ID" ] && [ -n "$NODE_SECRET" ] || die "registration response missing node_id or node_secret"

  # Harden permissions strictly before writing credentials.
  umask 077
  mkdir -p "$CONFIG_DIR"
  chmod 0700 "$CONFIG_DIR"

  CFG_TMP="${CONFIG_DIR}/.config.yaml.tmp.$$"
  {
    printf 'server:\n'
    printf '  addr: "%s"\n' "$(yaml_escape "$DERIVED_SERVER_ADDR")"
    printf '  url: "%s"\n' "$(yaml_escape "$DERIVED_SERVER_URL")"
    printf '\nauth:\n'
    printf '  node_id: "%s"\n' "$(yaml_escape "$NODE_ID")"
    printf '  node_secret: "%s"\n' "$(yaml_escape "$NODE_SECRET")"
    if [ -n "$CA_FILE" ]; then
      printf '\ntls:\n'
      printf '  ca_file: "%s"\n' "$(yaml_escape "$CA_FILE")"
    fi
  } > "$CFG_TMP"
  chmod 0600 "$CFG_TMP"
  mv -f "$CFG_TMP" "$CONFIG_PATH"
  chmod 0600 "$CONFIG_PATH"
  log "Wrote hardened configuration to ${CONFIG_PATH} (mode 0600)"

  if [ "$SKIP_SYSTEMD" = "1" ]; then
    log "Skipped systemd setup (--skip-systemd). Node registered as ${NODE_ID}."
    return
  fi

  if ! command -v systemctl >/dev/null 2>&1 || [ ! -d /run/systemd/system ]; then
    die "systemd is not active on this host; run ${BIN_PATH} -config ${CONFIG_PATH} manually or pass --skip-systemd"
  fi

  umask 022
  cat > "$SERVICE_PATH" <<EOF
[Unit]
Description=APIS Managed Node Agent (${NODE_NAME})
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=${BIN_PATH} -config ${CONFIG_PATH}
Restart=always
RestartSec=5
LimitNOFILE=65536
NoNewPrivileges=false

[Install]
WantedBy=multi-user.target
EOF

  systemctl daemon-reload
  systemctl enable --now "${SERVICE_NAME}"

  if systemctl is-active --quiet "${SERVICE_NAME}"; then
    log "SUCCESS: APIS Agent is active and connected (node_id=${NODE_ID})."
  else
    err "${SERVICE_NAME} failed to enter active state. Recent logs:"
    journalctl -u "${SERVICE_NAME}" -n 20 --no-pager >&2 || true
    exit 1
  fi
}

main() {
  parse_args "$@"
  case "$ACTION" in
    uninstall)
      do_uninstall
      ;;
    install)
      do_install
      ;;
    *)
      die "invalid action: ${ACTION}"
      ;;
  esac
}

main "$@"
