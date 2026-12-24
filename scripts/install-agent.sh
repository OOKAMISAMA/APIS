#!/bin/sh
# APIS Managed Node Agent Installer & Uninstaller
# Supports Linux amd64 / arm64, HTTPS-only transport hardening, Ed25519 SHA256SUMS.sig verification,
# SHA256SUMS integrity verification, online one-time token registration, 0600 config hardening
# (/etc/apis-agent/config.yaml), optional non-root --user execution, and systemd service lifecycle.
set -eu

BIN_PATH="/usr/local/bin/apis-agent"
CONFIG_DIR="/etc/apis-agent"
CONFIG_PATH="${CONFIG_DIR}/config.yaml"
WORK_DIR="/var/lib/apis-agent"
SERVICE_NAME="apis-agent"
SERVICE_PATH="/etc/systemd/system/${SERVICE_NAME}.service"

# Built-in Ed25519 release signing public key (44-char standard Base64 of raw 32-byte Ed25519 key,
# RFC 8032 / OpenSSL Ed25519 / Go crypto/ed25519 interoperable).
RELEASE_SIGNING_PUBLIC_KEY_PLACEHOLDER="REPLACE_WITH_APIS_RELEASE_ED25519_PUBLIC_KEY_B64"
RELEASE_SIGNING_PUBLIC_KEY="XPimvt3OFw+nzH3I9LqCNDnh2K1EDgZtJrTig3MK340="

ACTION="install"
SERVER_URL=""
REGISTER_TOKEN=""
TARGET_ARCH=""
NODE_NAME=""
NODE_TAGS=""
DOWNLOAD_BASE=""
CA_FILE=""
RUN_USER=""
RUN_GROUP=""
SIGNING_PUBKEY=""
SIGNING_PUBKEY_FILE=""
ALLOW_HTTP="0"
SKIP_SIG_VERIFY="0"
SKIP_SYSTEMD="0"
RELAY_ENABLED="0"
RELAY_LISTEN_ADDR=""
RELAY_MAX_CONNECTIONS="32"
RELAY_MAX_CONNECTIONS_SET="0"
RELAY_LISTEN_PORT=""
DERIVED_USE_INSECURE_TRANSPORT="0"
TMP_DIR=""
STAGE_BIN=""
CFG_TMP=""

log() {
  printf '[apis-install] %s\n' "$*"
}

warn() {
  printf '[apis-install] WARNING: %s\n' "$*" >&2
}

err() {
  printf '[apis-install] ERROR: %s\n' "$*" >&2
}

die() {
  err "$*"
  exit 1
}

cleanup() {
  if [ -n "${CFG_TMP:-}" ] && [ -e "$CFG_TMP" ]; then
    rm -f "$CFG_TMP"
  fi
  if [ -n "${STAGE_BIN:-}" ] && [ -e "$STAGE_BIN" ]; then
    rm -f "$STAGE_BIN"
  fi
  if [ -n "${TMP_DIR:-}" ] && [ -d "$TMP_DIR" ]; then
    rm -rf "$TMP_DIR"
  fi
}
trap cleanup EXIT INT TERM

usage() {
  cat <<'EOF'
Usage:
  install-agent.sh --server <URL> --token <TOKEN> [options]
  install-agent.sh --upgrade-only --server <URL> [options]
  install-agent.sh --uninstall

Options:
  --server <URL>              APIS control server base URL (https:// required by default)
  --token <TOKEN>             One-time registration token issued from APIS Web UI (install only)
  --upgrade-only              In-place binary upgrade preserving existing config.yaml, systemd unit, and binary owner/mode
  --arch <amd64|arm64>        Target CPU architecture (auto-detected if omitted)
  --name <NAME>               Node display name (defaults to system hostname)
  --tags <t1,t2>              Optional comma-separated node tags
  --download-base <URL>       Override Agent binary, SHA256SUMS & SHA256SUMS.sig download base URL (https:// required by default)
  --ca-file <PATH>            Optional custom CA certificate PEM path for TLS verification
  --user <USER>               Run apis-agent systemd unit as an existing non-root user with hardened defaults
  --signing-pubkey <BASE64>       Override Ed25519 release signing public key (44-char standard Base64 literal)
  --signing-pubkey-file <PATH>    Override Ed25519 release signing public key from an absolute, root-owned SPKI PEM file
  --allow-http                Allow insecure http:// for --server / --download-base (INSECURE: LAN/dev only)
  --skip-sig-verify           Skip SHA256SUMS.sig Ed25519 signature verification (INSECURE: unsigned local/dev builds only)
  --skip-systemd              Write binary and config without registering/starting systemd unit
  --enable-relay              Enable directional L4 TCP/TLS blind-forwarding relay mode (requires --relay-listen)
  --relay-listen <IP:PORT>    Internal interface IP:port for relay listener (e.g. 10.0.1.10:9443; never 0.0.0.0 or public IP)
  --relay-max-connections <N> Max concurrent relayed connections (1-1024, default 32; requires --enable-relay)
  --uninstall                 Stop service and remove apis-agent binary, unit, and config
  -h, --help                  Show this help message
EOF
}

require_root() {
  if [ "$(id -u)" -ne 0 ]; then
    die "root privileges are required; re-run with sudo"
  fi
}

has_extended_acl() {
  _acl_path="$1"
  if command -v getfacl >/dev/null 2>&1; then
    if getfacl --omit-header --absolute-names "$_acl_path" 2>/dev/null | grep -Eq '^(user:[^:]+:|group:[^:]+:|default:|mask:)'; then
      return 0
    fi
    return 1
  fi
  _acl_mode="$(ls -ld "$_acl_path" 2>/dev/null | awk '{print $1}')"
  case "$_acl_mode" in
    *+) return 0 ;;
    *)  return 1 ;;
  esac
}

clear_extended_acl() {
  _acl_target="$1"
  if command -v setfacl >/dev/null 2>&1; then
    if has_extended_acl "$_acl_target"; then
      if ! setfacl -b "$_acl_target"; then
        die "failed to clear extended POSIX ACL on ${_acl_target}"
      fi
    else
      setfacl -b "$_acl_target" 2>/dev/null || true
    fi
    return 0
  fi
  if has_extended_acl "$_acl_target"; then
    die "extended POSIX ACL detected on ${_acl_target}, but 'setfacl' is not installed; install the 'acl' package or remove ACLs first"
  fi
  log "setfacl not installed; verified no extended POSIX ACL present on ${_acl_target}"
}

parse_args() {
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --uninstall)
        if [ "$ACTION" = "upgrade" ]; then
          die "--uninstall and --upgrade-only cannot be used together"
        fi
        ACTION="uninstall"
        shift
        ;;
      --upgrade-only)
        if [ "$ACTION" = "uninstall" ]; then
          die "--upgrade-only and --uninstall cannot be used together"
        fi
        ACTION="upgrade"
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
      --user)
        [ "$#" -ge 2 ] || die "--user requires a value"
        RUN_USER="$2"
        shift 2
        ;;
      --user=*)
        RUN_USER="${1#*=}"
        shift
        ;;
      --signing-pubkey)
        [ "$#" -ge 2 ] || die "--signing-pubkey requires a value"
        SIGNING_PUBKEY="$2"
        shift 2
        ;;
      --signing-pubkey=*)
        SIGNING_PUBKEY="${1#*=}"
        shift
        ;;
      --signing-pubkey-file)
        [ "$#" -ge 2 ] || die "--signing-pubkey-file requires a value"
        SIGNING_PUBKEY_FILE="$2"
        shift 2
        ;;
      --signing-pubkey-file=*)
        SIGNING_PUBKEY_FILE="${1#*=}"
        shift
        ;;
      --allow-http)
        ALLOW_HTTP="1"
        shift
        ;;
      --skip-sig-verify)
        SKIP_SIG_VERIFY="1"
        shift
        ;;
      --skip-systemd)
        SKIP_SYSTEMD="1"
        shift
        ;;
      --enable-relay)
        RELAY_ENABLED="1"
        shift
        ;;
      --relay-listen)
        [ "$#" -ge 2 ] || die "--relay-listen requires a value"
        RELAY_LISTEN_ADDR="$2"
        shift 2
        ;;
      --relay-listen=*)
        RELAY_LISTEN_ADDR="${1#*=}"
        shift
        ;;
      --relay-max-connections)
        [ "$#" -ge 2 ] || die "--relay-max-connections requires a value"
        RELAY_MAX_CONNECTIONS="$2"
        RELAY_MAX_CONNECTIONS_SET="1"
        shift 2
        ;;
      --relay-max-connections=*)
        RELAY_MAX_CONNECTIONS="${1#*=}"
        RELAY_MAX_CONNECTIONS_SET="1"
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

validate_http_url() {
  label="$1"
  raw_url="$2"
  lower_url="$(printf '%s' "$raw_url" | tr '[:upper:]' '[:lower:]')"
  case "$lower_url" in
    https://*)
      return 0
      ;;
    http://*)
      if [ "$ALLOW_HTTP" != "1" ]; then
        die "${label} uses insecure http:// (${raw_url}); use https:// or explicitly pass --allow-http for isolated LAN/dev environments"
      fi
      warn "${label} uses plaintext http:// (${raw_url}) because --allow-http was explicitly set; TLS transport authentication is disabled"
      return 0
      ;;
    *)
      die "${label} must start with https:// (or http:// with --allow-http); got: ${raw_url}"
      ;;
  esac
}

normalize_url_scheme() {
  raw_url="${1%/}"
  lower_url="$(printf '%s' "$raw_url" | tr '[:upper:]' '[:lower:]')"
  case "$lower_url" in
    https://*)
      rest="$(printf '%s' "$raw_url" | cut -c9-)"
      printf 'https://%s' "$rest"
      ;;
    http://*)
      rest="$(printf '%s' "$raw_url" | cut -c8-)"
      printf 'http://%s' "$rest"
      ;;
    *)
      printf '%s' "$raw_url"
      ;;
  esac
}

validate_node_name() {
  if [ -z "$NODE_NAME" ]; then
    return 0
  fi

  # Reject newlines, carriage returns, and any ASCII control characters (0x01-0x1F, 0x7F)
  # to prevent systemd unit injection or log forging.
  stripped_name="$(printf '%s' "$NODE_NAME" | LC_ALL=C tr -d '\001-\037\177'; printf 'x')"
  if [ "$stripped_name" != "${NODE_NAME}x" ]; then
    die "invalid --name value: must not contain newlines, carriage returns, or control characters"
  fi
}

validate_run_user() {
  if [ -z "$RUN_USER" ]; then
    return 0
  fi

  # Pure POSIX case validation (avoids grep line-by-line matching and locale ranges):
  # enforces ^[a-z_][a-z0-9_-]*[$]?$ across the entire value including any newlines.
  case "$RUN_USER" in
    [!abcdefghijklmnopqrstuvwxyz_]*|*[!abcdefghijklmnopqrstuvwxyz0123456789_'$'-]*|*'$'?*)
      die "invalid --user value: ${RUN_USER} (expected a valid POSIX username)"
      ;;
  esac

  target_uid="$(id -u "$RUN_USER" 2>/dev/null || true)"
  if [ -z "$target_uid" ]; then
    die "user does not exist: ${RUN_USER} (create it first, e.g. useradd --system --no-create-home --shell /usr/sbin/nologin ${RUN_USER})"
  fi

  if [ "$target_uid" -eq 0 ]; then
    die "--user requires a non-root user (got UID 0 for '${RUN_USER}'); omit --user to run as root"
  fi

  RUN_GROUP="$(id -gn "$RUN_USER" 2>/dev/null || true)"
  [ -n "$RUN_GROUP" ] || die "failed to resolve primary group for user: ${RUN_USER}"
}

validate_relay_options() {
  RELAY_LISTEN_PORT=""

  if [ "$ACTION" != "install" ]; then
    if [ "$RELAY_ENABLED" = "1" ] || [ -n "$RELAY_LISTEN_ADDR" ] || [ "$RELAY_MAX_CONNECTIONS_SET" = "1" ]; then
      die "--enable-relay, --relay-listen, and --relay-max-connections cannot be used with --upgrade-only or --uninstall"
    fi
    return 0
  fi

  if [ "$RELAY_ENABLED" != "1" ]; then
    if [ -n "$RELAY_LISTEN_ADDR" ]; then
      die "--relay-listen requires --enable-relay"
    fi
    if [ "$RELAY_MAX_CONNECTIONS_SET" = "1" ]; then
      die "--relay-max-connections requires --enable-relay"
    fi
    return 0
  fi

  [ -n "$RELAY_LISTEN_ADDR" ] || die "--enable-relay requires --relay-listen <IP:PORT>"

  # Validate --relay-max-connections using pure POSIX case (prevents multiline bypass & integer overflow).
  case "$RELAY_MAX_CONNECTIONS" in
    ""|0*|[!123456789]*|*[!0123456789]*)
      die "invalid --relay-max-connections value: ${RELAY_MAX_CONNECTIONS} (expected integer 1-1024 without leading zeros)"
      ;;
  esac
  if [ "${#RELAY_MAX_CONNECTIONS}" -gt 4 ] || [ "$RELAY_MAX_CONNECTIONS" -lt 1 ] || [ "$RELAY_MAX_CONNECTIONS" -gt 1024 ]; then
    die "invalid --relay-max-connections value: ${RELAY_MAX_CONNECTIONS} (allowed range: 1-1024)"
  fi

  # Reject newlines, carriage returns, and ASCII control characters (sentinel pattern).
  stripped_relay="$(printf '%s' "$RELAY_LISTEN_ADDR" | LC_ALL=C tr -d '\001-\037\177'; printf 'x')"
  if [ "$stripped_relay" != "${RELAY_LISTEN_ADDR}x" ]; then
    die "invalid --relay-listen value: must not contain newlines, carriage returns, or control characters"
  fi
  case "$RELAY_LISTEN_ADDR" in
    *" "*|*"	"*|*"/"*|*"?"*|*"#"*|*"@"*|*"\\"*|*"'"*|*'"'*)
      die "invalid --relay-listen value: whitespace, quotes, and URL delimiters are not allowed"
      ;;
  esac

  case "$RELAY_LISTEN_ADDR" in
    \[*\]:*)
      relay_host="${RELAY_LISTEN_ADDR#\[}"
      relay_host="${relay_host%%\]:*}"
      relay_port="${RELAY_LISTEN_ADDR##*\]:}"
      case "$relay_host" in
        ""|*\[*|*\]*)
          die "invalid --relay-listen IPv6 address: ${RELAY_LISTEN_ADDR}"
          ;;
      esac
      relay_is_ipv6="1"
      ;;
    *:*:*)
      die "invalid --relay-listen value: IPv6 address must be wrapped in brackets (e.g. [fd00::1]:9443)"
      ;;
    *:*)
      relay_host="${RELAY_LISTEN_ADDR%:*}"
      relay_port="${RELAY_LISTEN_ADDR##*:}"
      case "$relay_host" in
        ""|*\[*|*\]*)
          die "invalid --relay-listen value: ${RELAY_LISTEN_ADDR} (expected internal IP:port)"
          ;;
      esac
      relay_is_ipv6="0"
      ;;
    *)
      die "invalid --relay-listen value: ${RELAY_LISTEN_ADDR} (expected internal IP:port, e.g. 10.0.1.10:9443)"
      ;;
  esac

  case "$relay_port" in
    ""|0*|[!123456789]*|*[!0123456789]*)
      die "invalid --relay-listen port: ${relay_port} (expected 1-65535 without leading zeros)"
      ;;
  esac
  if [ "${#relay_port}" -gt 5 ] || [ "$relay_port" -lt 1 ] || [ "$relay_port" -gt 65535 ]; then
    die "invalid --relay-listen port: ${relay_port} (allowed range: 1-65535)"
  fi
  RELAY_LISTEN_PORT="$relay_port"

  if [ "$relay_is_ipv6" = "1" ]; then
    relay_v6_ip="$relay_host"
    case "$relay_host" in
      *%*)
        relay_v6_ip="${relay_host%%%*}"
        relay_v6_zone="${relay_host#*%}"
        case "$relay_v6_zone" in
          ""|*%*|*[!abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-]*)
            die "invalid --relay-listen IPv6 zone identifier in: ${RELAY_LISTEN_ADDR}"
            ;;
        esac
        ;;
    esac
    case "$relay_v6_ip" in
      ""|*[!0123456789abcdefABCDEF:.]*)
        die "invalid --relay-listen IPv6 literal: ${RELAY_LISTEN_ADDR}"
        ;;
    esac
    case "$relay_v6_ip" in
      *:*) ;;
      *) die "invalid --relay-listen IPv6 literal: ${RELAY_LISTEN_ADDR}" ;;
    esac
    relay_v6_lower="$(printf '%s' "$relay_v6_ip" | tr '[:upper:]' '[:lower:]')"
    case "$relay_v6_lower" in
      ::|::0|0:0:0:0:0:0:0:0|::ffff:0.0.0.0|::ffff:0:0|::ffff:0000:0000)
        die "forbidden --relay-listen wildcard/unspecified IPv6 address: ${RELAY_LISTEN_ADDR}"
        ;;
      ff*)
        die "forbidden --relay-listen multicast IPv6 address: ${RELAY_LISTEN_ADDR}"
        ;;
      ::1|0:0:0:0:0:0:0:1)
        warn "--relay-listen uses loopback address (${RELAY_LISTEN_ADDR}); only local host connections will be able to reach the relay"
        ;;
    esac
  else
    case "$relay_host" in
      *[!0123456789.]*)
        die "invalid --relay-listen value: ${relay_host} must be an internal IP literal (not a hostname or wildcard)"
        ;;
      *.*.*.*.*)
        die "invalid --relay-listen IPv4 address: ${RELAY_LISTEN_ADDR}"
        ;;
      *.*.*.*)
        ;;
      *)
        die "invalid --relay-listen IPv4 address: ${RELAY_LISTEN_ADDR}"
        ;;
    esac

    old_ifs="$IFS"
    IFS='.'
    set -- $relay_host
    IFS="$old_ifs"
    [ "$#" -eq 4 ] || die "invalid --relay-listen IPv4 address: ${RELAY_LISTEN_ADDR}"
    o1="$1"; o2="$2"; o3="$3"; o4="$4"
    for oct in "$o1" "$o2" "$o3" "$o4"; do
      case "$oct" in
        ""|0[0123456789]*|*[!0123456789]*)
          die "invalid --relay-listen IPv4 octet '${oct}' in ${RELAY_LISTEN_ADDR}"
          ;;
      esac
      if [ "${#oct}" -gt 3 ] || [ "$oct" -gt 255 ]; then
        die "invalid --relay-listen IPv4 octet '${oct}' in ${RELAY_LISTEN_ADDR}"
      fi
    done

    if [ "$o1" -eq 0 ] && [ "$o2" -eq 0 ] && [ "$o3" -eq 0 ] && [ "$o4" -eq 0 ]; then
      die "forbidden --relay-listen wildcard address 0.0.0.0 (must bind a specific internal interface IP)"
    fi
    if [ "$o1" -eq 255 ] && [ "$o2" -eq 255 ] && [ "$o3" -eq 255 ] && [ "$o4" -eq 255 ]; then
      die "forbidden --relay-listen broadcast address: ${RELAY_LISTEN_ADDR}"
    fi
    if [ "$o1" -ge 224 ] && [ "$o1" -le 239 ]; then
      die "forbidden --relay-listen multicast address: ${RELAY_LISTEN_ADDR}"
    fi

    relay_ipv4_internal="0"
    if [ "$o1" -eq 10 ]; then
      relay_ipv4_internal="1"
    elif [ "$o1" -eq 172 ] && [ "$o2" -ge 16 ] && [ "$o2" -le 31 ]; then
      relay_ipv4_internal="1"
    elif [ "$o1" -eq 192 ] && [ "$o2" -eq 168 ]; then
      relay_ipv4_internal="1"
    elif [ "$o1" -eq 100 ] && [ "$o2" -ge 64 ] && [ "$o2" -le 127 ]; then
      relay_ipv4_internal="1"
    elif [ "$o1" -eq 169 ] && [ "$o2" -eq 254 ]; then
      relay_ipv4_internal="1"
    elif [ "$o1" -eq 127 ]; then
      relay_ipv4_internal="1"
      warn "--relay-listen uses loopback address (${RELAY_LISTEN_ADDR}); only local host connections will be able to reach the relay"
    fi
    if [ "$relay_ipv4_internal" != "1" ]; then
      die "forbidden --relay-listen non-internal/public IPv4 address: ${RELAY_LISTEN_ADDR} (must bind a private/internal IP)"
    fi
  fi
}

curl_fetch() {
  if [ "$ALLOW_HTTP" = "1" ]; then
    if [ -n "$CA_FILE" ]; then
      curl --proto '=http,https' --proto-redir '=http,https' --cacert "$CA_FILE" "$@"
    else
      curl --proto '=http,https' --proto-redir '=http,https' "$@"
    fi
  else
    if [ -n "$CA_FILE" ]; then
      curl --proto '=https' --proto-redir '=https' --tlsv1.2 --cacert "$CA_FILE" "$@"
    else
      curl --proto '=https' --proto-redir '=https' --tlsv1.2 "$@"
    fi
  fi
}

validate_signing_pubkey_file() {
  file_path="$1"
  case "$file_path" in
    /*) ;;
    *)
      die "--signing-pubkey-file must be an absolute path: ${file_path}"
      ;;
  esac
  if [ -L "$file_path" ]; then
    die "refusing symlink for signing public key file: ${file_path}"
  fi
  [ -f "$file_path" ] && [ -r "$file_path" ] || die "signing public key file is not a readable regular file: ${file_path}"

  if [ "$(id -u)" -eq 0 ]; then
    file_uid="$(stat -c '%u' "$file_path" 2>/dev/null || stat -f '%u' "$file_path" 2>/dev/null || true)"
    if [ "$file_uid" != "0" ]; then
      die "signing public key file must be owned by root (uid 0): ${file_path}"
    fi
  fi

  # R-18: Reject group- or world-writable signing public key files (mode bits 022).
  file_mode="$(stat -c '%a' "$file_path" 2>/dev/null || stat -f '%Lp' "$file_path" 2>/dev/null || true)"
  case "$file_mode" in
    ""|*[!01234567]*)
      die "unable to inspect permissions for signing public key file: ${file_path}"
      ;;
  esac
  mode_tail="$file_mode"
  while [ "${#mode_tail}" -gt 2 ]; do
    mode_tail="${mode_tail#?}"
  done
  case "$mode_tail" in
    [2367]*|?[2367])
      die "signing public key file must not be group- or world-writable (mode ${file_mode}): ${file_path}"
      ;;
  esac
}

prepare_signing_pubkey_pem() {
  out_pem="$1"

  if [ -n "$SIGNING_PUBKEY" ] && [ -n "$SIGNING_PUBKEY_FILE" ]; then
    die "--signing-pubkey and --signing-pubkey-file cannot be used together"
  fi

  if [ -n "$SIGNING_PUBKEY_FILE" ]; then
    validate_signing_pubkey_file "$SIGNING_PUBKEY_FILE"
    cp "$SIGNING_PUBKEY_FILE" "$out_pem"
    return 0
  fi

  key_input="$SIGNING_PUBKEY"
  if [ -z "$key_input" ]; then
    key_input="$RELEASE_SIGNING_PUBLIC_KEY"
  fi

  if [ -z "$key_input" ] || [ "$key_input" = "$RELEASE_SIGNING_PUBLIC_KEY_PLACEHOLDER" ]; then
    die "release signing public key is not configured (placeholder still set); pass --signing-pubkey <BASE64> or --signing-pubkey-file <ABS_PEM_PATH>, or use --skip-sig-verify ONLY for unsigned local/dev builds"
  fi

  case "$key_input" in
    *"BEGIN PUBLIC KEY"*)
      printf '%s\n' "$key_input" > "$out_pem"
      return 0
      ;;
  esac

  # SEC-08: Always parse strict 44-char Base64 literals FIRST before any
  # filesystem path check so a file in cwd named after the public key can
  # never shadow the pinned Ed25519 trust root.
  cleaned_b64="$(printf '%s' "$key_input" | tr -d ' \t\r\n')"
  if printf '%s' "$cleaned_b64" | grep -Eq '^[A-Za-z0-9+/]{43}=$'; then
    # RFC 8410 SPKI DER prefix for Ed25519 (OID 1.3.101.112):
    # hex 302a300506032b6570032100 = 12 bytes = 96 bits = exact 16 Base64 chars "MCowBQYDK2VwAyEA".
    printf '%s\n' '-----BEGIN PUBLIC KEY-----' "MCowBQYDK2VwAyEA${cleaned_b64}" '-----END PUBLIC KEY-----' > "$out_pem"
    return 0
  fi

  # Legacy compatibility only for explicit --signing-pubkey with an absolute
  # path; built-in keys and relative paths are NEVER read from the filesystem.
  if [ -n "$SIGNING_PUBKEY" ]; then
    case "$key_input" in
      /*)
        validate_signing_pubkey_file "$key_input"
        cp "$key_input" "$out_pem"
        return 0
        ;;
    esac
  fi

  die "invalid Ed25519 signing public key (expected 44-char standard Base64 literal, or pass --signing-pubkey-file <ABS_PEM_PATH>)"
}

verify_sha256sums_signature() {
  sums_file="$1"
  sig_b64_file="$2"

  if [ "$SKIP_SIG_VERIFY" = "1" ]; then
    warn "Skipping SHA256SUMS.sig Ed25519 signature verification (--skip-sig-verify); DO NOT use in production!"
    return 0
  fi

  openssl_bin=""
  if command -v openssl >/dev/null 2>&1 && openssl pkeyutl -help 2>&1 | grep -q -- '-rawin'; then
    openssl_bin="openssl"
  elif command -v openssl11 >/dev/null 2>&1 && openssl11 pkeyutl -help 2>&1 | grep -q -- '-rawin'; then
    openssl_bin="openssl11"
    log "Detected legacy default openssl; using openssl11 for Ed25519 signature verification."
  else
    if command -v openssl >/dev/null 2>&1; then
      ossl_ver="$(openssl version 2>/dev/null || echo unknown)"
      die "installed openssl (${ossl_ver}) does not support Ed25519 (-rawin requires OpenSSL >= 1.1.1); install openssl11 (e.g. 'yum install -y epel-release && yum install -y openssl11' on CentOS/RHEL 7) or pass --skip-sig-verify when installing over trusted HTTPS"
    fi
    die "openssl (>= 1.1.1 with Ed25519 support) is required to verify SHA256SUMS.sig (or pass --skip-sig-verify for unsigned local/dev builds)"
  fi

  pub_pem="${TMP_DIR}/release-signing.pub.pem"
  sig_bin="${TMP_DIR}/SHA256SUMS.sig.bin"
  prepare_signing_pubkey_pem "$pub_pem"

  if [ "$openssl_bin" = "openssl" ]; then
    if ! tr -d '\r\n' < "$sig_b64_file" | openssl base64 -d -A > "$sig_bin" 2>/dev/null; then
      die "failed to Base64-decode SHA256SUMS.sig"
    fi
  else
    if ! tr -d '\r\n' < "$sig_b64_file" | "$openssl_bin" base64 -d -A > "$sig_bin" 2>/dev/null; then
      die "failed to Base64-decode SHA256SUMS.sig"
    fi
  fi

  sig_len="$(wc -c < "$sig_bin" | tr -d '[:space:]')"
  if [ "$sig_len" != "64" ]; then
    die "invalid Ed25519 signature length in SHA256SUMS.sig (got ${sig_len} bytes, expected 64)"
  fi

  verify_err_file="${TMP_DIR}/openssl-verify.err"
  if [ "$openssl_bin" = "openssl" ]; then
    if ! openssl pkeyutl -verify -rawin -pubin -inkey "$pub_pem" -sigfile "$sig_bin" -in "$sums_file" >/dev/null 2>"$verify_err_file"; then
      verify_err="$(tr '\r\n' '  ' < "$verify_err_file" 2>/dev/null || true)"
      die "SHA256SUMS.sig Ed25519 signature verification FAILED! Refusing to install binary (${verify_err})"
    fi
  else
    if ! "$openssl_bin" pkeyutl -verify -rawin -pubin -inkey "$pub_pem" -sigfile "$sig_bin" -in "$sums_file" >/dev/null 2>"$verify_err_file"; then
      verify_err="$(tr '\r\n' '  ' < "$verify_err_file" 2>/dev/null || true)"
      die "SHA256SUMS.sig Ed25519 signature verification FAILED! Refusing to install binary (${verify_err})"
    fi
  fi

  log "SHA256SUMS.sig Ed25519 signature verified."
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
    -e 's|\\|\\\\|g' \
    -e 's|"|\\"|g' \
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
    | sed -n "s|.*\"${key}\"[[:space:]]*:[[:space:]]*\"\([^\"]*\)\".*|\1|p"
}

extract_json_string_array() {
  json_body="$1"
  key="$2"
  printf '%s' "$json_body" \
    | tr -d '\r\n' \
    | awk -v k="\"${key}\"" '
      {
        idx = index($0, k)
        if (idx == 0) exit 0
        rest = substr($0, idx + length(k))
        if (match(rest, /^[[:space:]]*:[[:space:]]*\[/)) {
          rest = substr(rest, RSTART + RLENGTH)
          end_idx = index(rest, "]")
          if (end_idx == 0) exit 0
          inner = substr(rest, 1, end_idx - 1)
          while (match(inner, /"[^"]*"/)) {
            item = substr(inner, RSTART + 1, RLENGTH - 2)
            if (length(item) > 0) print item
            inner = substr(inner, RSTART + RLENGTH)
          }
        }
      }
    '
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
  normalized="$(normalize_url_scheme "$SERVER_URL")"
  case "$normalized" in
    https://*)
      ws_scheme="wss"
      default_port="443"
      DERIVED_USE_INSECURE_TRANSPORT="0"
      rest="${normalized#https://}"
      ;;
    http://*)
      if [ "$ALLOW_HTTP" != "1" ]; then
        die "--server uses insecure http:// (${SERVER_URL}); use https:// or explicitly pass --allow-http"
      fi
      ws_scheme="ws"
      default_port="80"
      DERIVED_USE_INSECURE_TRANSPORT="1"
      rest="${normalized#http://}"
      ;;
    *)
      die "--server must start with https:// (or http:// with --allow-http); got: ${SERVER_URL}"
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

  if [ ! -L "$CONFIG_DIR" ] && [ -d "$CONFIG_DIR" ]; then
    rmdir "$CONFIG_DIR" >/dev/null 2>&1 || rm -rf "$CONFIG_DIR"
    log "Removed ${CONFIG_DIR}"
  fi

  if [ ! -L "$WORK_DIR" ] && [ -d "$WORK_DIR" ]; then
    rmdir "$WORK_DIR" >/dev/null 2>&1 || true
  fi

  log "APIS Agent has been completely uninstalled."
}

download_and_verify_binary() {
  BIN_NAME="apis-agent-linux-${TARGET_ARCH}"
  TMP_DIR="$(mktemp -d)"
  chmod 0700 "$TMP_DIR"

  log "Detected architecture: linux/${TARGET_ARCH}"
  log "Downloading SHA256SUMS from ${DOWNLOAD_BASE}..."

  curl_fetch -fsSL "${DOWNLOAD_BASE}/SHA256SUMS" -o "${TMP_DIR}/SHA256SUMS" \
    || die "failed to download ${DOWNLOAD_BASE}/SHA256SUMS"

  if [ "$SKIP_SIG_VERIFY" != "1" ]; then
    log "Downloading SHA256SUMS.sig from ${DOWNLOAD_BASE}..."
    curl_fetch -fsSL "${DOWNLOAD_BASE}/SHA256SUMS.sig" -o "${TMP_DIR}/SHA256SUMS.sig" \
      || die "failed to download ${DOWNLOAD_BASE}/SHA256SUMS.sig (use --skip-sig-verify ONLY for unsigned local/dev builds)"
  fi
  verify_sha256sums_signature "${TMP_DIR}/SHA256SUMS" "${TMP_DIR}/SHA256SUMS.sig"

  EXPECTED_SHA="$(lookup_expected_sha256 "${TMP_DIR}/SHA256SUMS" "$BIN_NAME")"
  [ -n "$EXPECTED_SHA" ] || die "SHA256SUMS does not contain a valid checksum entry for ${BIN_NAME}"

  log "Downloading ${BIN_NAME} from ${DOWNLOAD_BASE}..."
  curl_fetch -fsSL "${DOWNLOAD_BASE}/${BIN_NAME}" -o "${TMP_DIR}/${BIN_NAME}" \
    || die "failed to download ${DOWNLOAD_BASE}/${BIN_NAME}"

  ACTUAL_SHA="$(compute_sha256 "${TMP_DIR}/${BIN_NAME}")"
  if [ "$ACTUAL_SHA" != "$EXPECTED_SHA" ]; then
    die "SHA-256 verification failed for ${BIN_NAME}! expected=${EXPECTED_SHA} actual=${ACTUAL_SHA}"
  fi
  log "SHA-256 integrity verified (${ACTUAL_SHA})"
}

probe_existing_binary_attrs() {
  ORIG_OWNER="0:0"
  ORIG_MODE="0755"
  if [ ! -f "$BIN_PATH" ]; then
    return 0
  fi

  probed_owner="$(stat -c '%u:%g' "$BIN_PATH" 2>/dev/null || stat -f '%u:%g' "$BIN_PATH" 2>/dev/null || true)"
  case "$probed_owner" in
    *[!0123456789:]*)
      ;;
    *:*)
      if [ -n "${probed_owner%%:*}" ] && [ -n "${probed_owner#*:}" ]; then
        ORIG_OWNER="$probed_owner"
      fi
      ;;
  esac

  probed_mode="$(stat -c '%a' "$BIN_PATH" 2>/dev/null || stat -f '%Lp' "$BIN_PATH" 2>/dev/null || true)"
  case "$probed_mode" in
    ""|*[!01234567]*)
      ;;
    *)
      ORIG_MODE="$probed_mode"
      ;;
  esac
}

do_upgrade_only() {
  require_root
  command -v curl >/dev/null 2>&1 || die "curl is required but not found in PATH"

  if [ ! -f "$CONFIG_PATH" ]; then
    die "existing configuration not found at ${CONFIG_PATH}; run a full install with --token instead of --upgrade-only"
  fi
  if [ -n "$CA_FILE" ] && [ ! -r "$CA_FILE" ]; then
    die "--ca-file is not readable: ${CA_FILE}"
  fi
  if [ -z "$SERVER_URL" ] && [ -z "$DOWNLOAD_BASE" ]; then
    die "--server or --download-base is required for --upgrade-only"
  fi

  if [ -n "$SERVER_URL" ]; then
    SERVER_URL="$(normalize_url_scheme "$SERVER_URL")"
    validate_http_url "--server" "$SERVER_URL"
  fi
  if [ -z "$DOWNLOAD_BASE" ]; then
    DOWNLOAD_BASE="${SERVER_URL}/downloads"
  else
    DOWNLOAD_BASE="$(normalize_url_scheme "$DOWNLOAD_BASE")"
    validate_http_url "--download-base" "$DOWNLOAD_BASE"
  fi

  detect_arch

  # 1. Download, verify Ed25519 signature & SHA-256, and run --version preflight
  #    STRICTLY BEFORE stopping any running apis-agent service.
  download_and_verify_binary
  chmod 0700 "${TMP_DIR}/${BIN_NAME}"
  NEW_VER_LINE="$("${TMP_DIR}/${BIN_NAME}" --version 2>&1)" \
    || die "downloaded binary failed --version preflight check; aborting upgrade without touching running service"
  log "Preflight check passed: ${NEW_VER_LINE}"

  # 2. Capture existing binary owner/mode (preserving non-root or custom permissions).
  probe_existing_binary_attrs

  # 3. Stop existing systemd unit ONLY if unit exists and --skip-systemd is not set.
  HAS_SYSTEMD_UNIT="0"
  if [ "$SKIP_SYSTEMD" != "1" ] && command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ] && [ -f "$SERVICE_PATH" ]; then
    HAS_SYSTEMD_UNIT="1"
    if systemctl is-active --quiet "${SERVICE_NAME}" 2>/dev/null; then
      log "Stopping running ${SERVICE_NAME} service before atomic binary swap..."
      systemctl stop "${SERVICE_NAME}" || true
    fi
  fi

  # 4. Atomic same-directory replacement; NEVER modify config.yaml or systemd unit.
  BIN_DIR="$(dirname "$BIN_PATH")"
  mkdir -p "$BIN_DIR"
  STAGE_BIN="${BIN_PATH}.upgrade.tmp.$$"
  cp "${TMP_DIR}/${BIN_NAME}" "$STAGE_BIN"
  chmod "$ORIG_MODE" "$STAGE_BIN"
  chown "$ORIG_OWNER" "$STAGE_BIN"
  mv -f "$STAGE_BIN" "$BIN_PATH"
  STAGE_BIN=""
  log "Atomically upgraded ${BIN_PATH} (owner=${ORIG_OWNER}, mode=${ORIG_MODE}); preserved ${CONFIG_PATH} and ${SERVICE_PATH}."

  # 5. Restart existing systemd service if managed by systemd.
  if [ "$HAS_SYSTEMD_UNIT" != "1" ]; then
    log "Skipped systemd restart (unit not present or --skip-systemd set)."
    return 0
  fi

  systemctl start "${SERVICE_NAME}"
  if systemctl is-active --quiet "${SERVICE_NAME}"; then
    log "SUCCESS: ${SERVICE_NAME} upgraded and active (${NEW_VER_LINE})."
  else
    err "${SERVICE_NAME} failed to enter active state after upgrade. Recent logs:"
    journalctl -u "${SERVICE_NAME}" -n 20 --no-pager >&2 || true
    exit 1
  fi
}

do_install() {
  require_root
  command -v curl >/dev/null 2>&1 || die "curl is required but not found in PATH"

  [ -n "$SERVER_URL" ] || die "--server is required"
  [ -n "$REGISTER_TOKEN" ] || die "--token is required"
  if [ -n "$CA_FILE" ] && [ ! -r "$CA_FILE" ]; then
    die "--ca-file is not readable: ${CA_FILE}"
  fi

  validate_node_name
  validate_run_user

  SERVER_URL="$(normalize_url_scheme "$SERVER_URL")"
  validate_http_url "--server" "$SERVER_URL"
  derive_endpoints

  if [ "$RELAY_ENABLED" = "1" ]; then
    lower_relay="$(printf '%s' "$RELAY_LISTEN_ADDR" | tr '[:upper:]' '[:lower:]')"
    lower_server="$(printf '%s' "$DERIVED_SERVER_ADDR" | tr '[:upper:]' '[:lower:]')"
    if [ "$lower_relay" = "$lower_server" ]; then
      die "--relay-listen (${RELAY_LISTEN_ADDR}) cannot point to the same address as --server (${DERIVED_SERVER_ADDR})"
    fi
    if [ "$DERIVED_USE_INSECURE_TRANSPORT" = "1" ]; then
      warn "Relay mode is enabled with plaintext http:// (--allow-http); relayed command traffic and output will NOT have end-to-end TLS encryption! Use only in fully trusted isolated networks."
    fi
    if [ -n "$RUN_USER" ] && [ -n "$RELAY_LISTEN_PORT" ] && [ "$RELAY_LISTEN_PORT" -lt 1024 ]; then
      warn "--user '${RUN_USER}' with privileged relay port ${RELAY_LISTEN_PORT} (< 1024) may fail to bind under NoNewPrivileges=true; recommend port >= 1024 (e.g. 9443)"
    fi
  fi

  detect_arch

  if [ -z "$DOWNLOAD_BASE" ]; then
    DOWNLOAD_BASE="${SERVER_URL}/downloads"
  else
    DOWNLOAD_BASE="$(normalize_url_scheme "$DOWNLOAD_BASE")"
    validate_http_url "--download-base" "$DOWNLOAD_BASE"
  fi

  download_and_verify_binary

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
  if [ "$RELAY_ENABLED" = "1" ]; then
    REG_PAYLOAD="${REG_PAYLOAD},\"relay_listen_addr\":\"$(json_escape "$RELAY_LISTEN_ADDR")\""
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

  SERVER_PUB_KEYS="$(extract_json_string_array "$REG_BODY" "server_public_keys")"
  if [ -z "$SERVER_PUB_KEYS" ]; then
    SINGLE_PUB_KEY="$(extract_json_string "$REG_BODY" "server_public_key")"
    if [ -n "$SINGLE_PUB_KEY" ]; then
      SERVER_PUB_KEYS="$SINGLE_PUB_KEY"
    fi
  fi
  [ -n "$SERVER_PUB_KEYS" ] || die "registration response missing server_public_key(s)"

  # SEC-09: Harden CONFIG_DIR strictly BEFORE touching CONFIG_PATH.
  # Reject symlinks and immediately lock directory ownership to root:root 0700
  # so a non-root user from any prior installation can never swap config.yaml
  # for a symlink while root writes/chmods/chowns it.
  umask 077
  if [ -L "$CONFIG_DIR" ]; then
    die "refusing symlink config directory: ${CONFIG_DIR}"
  fi
  mkdir -p "$CONFIG_DIR"
  if [ -L "$CONFIG_DIR" ] || [ ! -d "$CONFIG_DIR" ]; then
    die "config directory is not a safe directory: ${CONFIG_DIR}"
  fi
  chown -h 0:0 "$CONFIG_DIR"
  chmod 0700 "$CONFIG_DIR"
  clear_extended_acl "$CONFIG_DIR"

  if [ -L "$CONFIG_PATH" ]; then
    rm -f "$CONFIG_PATH"
  fi

  # Stage inside the root-locked CONFIG_DIR so final mv is an atomic same-FS
  # rename(2) that never follows a destination symlink.
  CFG_TMP="$(mktemp "${CONFIG_DIR}/.config.yaml.tmp.XXXXXX")"
  chmod 0600 "$CFG_TMP"
  {
    printf 'server:\n'
    printf '  addr: "%s"\n' "$(yaml_escape "$DERIVED_SERVER_ADDR")"
    printf '  url: "%s"\n' "$(yaml_escape "$DERIVED_SERVER_URL")"
    printf '\nauth:\n'
    printf '  node_id: "%s"\n' "$(yaml_escape "$NODE_ID")"
    printf '  node_secret: "%s"\n' "$(yaml_escape "$NODE_SECRET")"
    printf '  server_public_key:\n'
    printf '%s\n' "$SERVER_PUB_KEYS" | while IFS= read -r pub_key; do
      [ -n "$pub_key" ] || continue
      printf '    - "%s"\n' "$(yaml_escape "$pub_key")"
    done
    if [ "$RELAY_ENABLED" = "1" ]; then
      printf '\nrelay:\n'
      printf '  enabled: true\n'
      printf '  listen_addr: "%s"\n' "$(yaml_escape "$RELAY_LISTEN_ADDR")"
      printf '  max_connections: %s\n' "$RELAY_MAX_CONNECTIONS"
    fi
    if [ -n "$CA_FILE" ]; then
      printf '\ntls:\n'
      printf '  ca_file: "%s"\n' "$(yaml_escape "$CA_FILE")"
    fi
  } > "$CFG_TMP"

  if [ -L "$CFG_TMP" ] || [ ! -f "$CFG_TMP" ]; then
    die "temporary config file failed safety check: ${CFG_TMP}"
  fi

  if [ -n "$RUN_USER" ]; then
    # Keep CONFIG_DIR and CONFIG_PATH owned by root:<run-group> (0750 / 0640)
    # so the managed service user can read config.yaml but cannot unlink,
    # rename, or plant symlinks inside /etc/apis-agent.
    chown -h "0:${RUN_GROUP}" "$CFG_TMP"
    chmod 0640 "$CFG_TMP"
    mv -f "$CFG_TMP" "$CONFIG_PATH"
    CFG_TMP=""
    chown -h "0:${RUN_GROUP}" "$CONFIG_DIR"
    chmod 0750 "$CONFIG_DIR"
    clear_extended_acl "$CONFIG_DIR"
    clear_extended_acl "$CONFIG_PATH"
    log "Wrote hardened configuration to ${CONFIG_PATH} (owner root:${RUN_GROUP}, dir 0750, file 0640)"
    if [ -n "$CA_FILE" ] && command -v su >/dev/null 2>&1; then
      if ! su -s /bin/sh "$RUN_USER" -c 'test -r "$1"' _ "$CA_FILE" 2>/dev/null; then
        warn "user '${RUN_USER}' cannot read --ca-file (${CA_FILE}); ensure it is readable before starting ${SERVICE_NAME}"
      fi
    fi
  else
    chown -h 0:0 "$CFG_TMP"
    chmod 0600 "$CFG_TMP"
    mv -f "$CFG_TMP" "$CONFIG_PATH"
    CFG_TMP=""
    chown -h 0:0 "$CONFIG_DIR"
    chmod 0700 "$CONFIG_DIR"
    log "Wrote hardened configuration to ${CONFIG_PATH} (owner root:root, mode 0600)"
  fi

  # SEC-01: Prepare a dedicated non-'/' WorkingDirectory for the systemd service
  # so relative commands never execute with cwd='/'.
  if [ -L "$WORK_DIR" ]; then
    die "refusing symlink working directory: ${WORK_DIR}"
  fi
  mkdir -p "$WORK_DIR"
  if [ -L "$WORK_DIR" ] || [ ! -d "$WORK_DIR" ]; then
    die "working directory is not a safe directory: ${WORK_DIR}"
  fi
  if [ -n "$RUN_USER" ]; then
    chown -h "0:${RUN_GROUP}" "$WORK_DIR"
    chmod 0750 "$WORK_DIR"
  else
    chown -h 0:0 "$WORK_DIR"
    chmod 0700 "$WORK_DIR"
  fi

  if [ "$RELAY_ENABLED" = "1" ]; then
    log "Validating generated configuration (including relay settings) with apis-agent --check-config..."
    if [ "$DERIVED_USE_INSECURE_TRANSPORT" = "1" ]; then
      if ! "$BIN_PATH" -config "$CONFIG_PATH" --allow-insecure-transport --check-config; then
        err "apis-agent --check-config failed for ${CONFIG_PATH}; aborting before starting service."
        err "NOTE: online node registration may have already succeeded on the central server (node_id=${NODE_ID}). Please inspect or revoke/delete this node record on the APIS server before re-installing with corrected parameters."
        exit 1
      fi
    else
      if ! "$BIN_PATH" -config "$CONFIG_PATH" --check-config; then
        err "apis-agent --check-config failed for ${CONFIG_PATH}; aborting before starting service."
        err "NOTE: online node registration may have already succeeded on the central server (node_id=${NODE_ID}). Please inspect or revoke/delete this node record on the APIS server before re-installing with corrected parameters."
        exit 1
      fi
    fi
  fi

  if [ "$SKIP_SYSTEMD" = "1" ]; then
    log "Skipped systemd setup (--skip-systemd). Node registered as ${NODE_ID}."
    return
  fi

  if ! command -v systemctl >/dev/null 2>&1 || [ ! -d /run/systemd/system ]; then
    die "systemd is not active on this host; run ${BIN_PATH} -config ${CONFIG_PATH} manually or pass --skip-systemd"
  fi

  EXEC_START="${BIN_PATH} -config ${CONFIG_PATH}"
  if [ "$DERIVED_USE_INSECURE_TRANSPORT" = "1" ]; then
    warn "Appending --allow-insecure-transport to systemd ExecStart because --server uses plaintext http:// (--allow-http)"
    EXEC_START="${EXEC_START} --allow-insecure-transport"
  fi

  UNIT_DESC_NAME="$(printf '%s' "$NODE_NAME" | LC_ALL=C tr -d '\001-\037\177')"
  umask 022
  if [ -n "$RUN_USER" ]; then
    cat > "$SERVICE_PATH" <<EOF
[Unit]
Description=APIS Managed Node Agent (${UNIT_DESC_NAME})
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=${RUN_USER}
Group=${RUN_GROUP}
WorkingDirectory=${WORK_DIR}
ExecStart=${EXEC_START}
Restart=always
RestartSec=5
LimitNOFILE=65536
# Hardened least-privilege defaults for non-root execution.
# Note: If restricted sudoers rules are needed to modify system configuration,
# override via 'systemctl edit ${SERVICE_NAME}': set NoNewPrivileges=false and
# adjust ProtectSystem (e.g. ProtectSystem=false or ReadWritePaths=...) as needed.
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=full
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectControlGroups=true

[Install]
WantedBy=multi-user.target
EOF
    log "Configured non-root systemd unit for user '${RUN_USER}' (${SERVICE_PATH})"
  else
    cat > "$SERVICE_PATH" <<EOF
[Unit]
Description=APIS Managed Node Agent (${UNIT_DESC_NAME})
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
WorkingDirectory=${WORK_DIR}
ExecStart=${EXEC_START}
Restart=always
RestartSec=5
LimitNOFILE=65536
NoNewPrivileges=false

[Install]
WantedBy=multi-user.target
EOF
    log "Tip: For least-privilege deployment, consider re-installing with --user <non-root-user>."
  fi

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
  validate_relay_options
  case "$ACTION" in
    uninstall)
      do_uninstall
      ;;
    upgrade)
      do_upgrade_only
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
