#!/usr/bin/env bash
set -euo pipefail

# sub-ha Dual-Mode Installer (Online & Air-Gapped Offline)
#
# Online mode (default):
#   sudo bash install.sh
#   sudo bash install.sh --proxy socks5://127.0.0.1:10808
#   sudo bash install.sh --mirror https://ghproxy.example.com/
#
# Offline / Air-Gapped mode (zero internet required):
#   sudo bash install.sh --offline /root/sub-ha-offline-linux-amd64.tar.gz
#   tar -xzf sub-ha-offline-linux-amd64.tar.gz && cd sub-ha-offline && sudo bash install.sh --offline
#
# Uninstall:
#   sudo bash install.sh --uninstall
#   sudo bash install.sh --uninstall --purge

REPO="sahmadiut/sub-ha"
SUBHA_VERSION="latest"
XRAY_VERSION="v24.12.31"
PROXY_URL=""
MIRROR_PREFIX=""
OFFLINE_MODE=0
OFFLINE_SOURCE=""
UNINSTALL_MODE=0
PURGE_CONFIGS=0

BIN_DIR="/usr/local/bin"
ETC_DIR="/etc/sub-ha"
RUN_DIR="/run/sub-ha"
SERVICE_PATH="/etc/systemd/system/sub-ha.service"

usage() {
  cat <<'EOF'
sub-ha installer

Usage:
  install.sh [options]

Options:
  --offline [PATH]       Install offline from a bundle .tar.gz or extracted directory (default: current dir)
  --proxy URL            Pass proxy URL to curl in online mode (e.g. socks5://127.0.0.1:10808)
  --mirror PREFIX        Prefix GitHub download URLs with a mirror (e.g. https://ghproxy.example.com/)
  --repo OWNER/REPO      GitHub repository for online downloads (default: sahmadiut/sub-ha)
  --version TAG          Specific sub-ha release tag to install (default: latest)
  --xray-version TAG     Pinned Xray-core release tag for online mode (default: v24.12.31)
  --uninstall            Remove sub-ha binary and systemd service (keeps /etc/sub-ha by default)
  --purge                With --uninstall, also remove /etc/sub-ha configuration files
  -h, --help             Show this help message
EOF
}

log()  { printf '[sub-ha] %s\n' "$*"; }
warn() { printf '[sub-ha] WARNING: %s\n' "$*" >&2; }
die()  { printf '[sub-ha] ERROR: %s\n' "$*" >&2; exit 1; }

require_root() {
  if [[ "${EUID:-$(id -u)}" -ne 0 ]]; then
    die "Please run as root (e.g. sudo bash $0 $*)"
  fi
}

detect_arch() {
  local raw
  raw="$(uname -m)"
  case "$raw" in
    x86_64|amd64)  echo "amd64" ;;
    aarch64|arm64) echo "arm64" ;;
    *) die "Unsupported architecture: ${raw} (supported: amd64, arm64)" ;;
  esac
}

curl_fetch() {
  local url="$1"
  local out="$2"
  local final_url="${MIRROR_PREFIX}${url}"
  local args=(-fsSL --connect-timeout 15 --max-time 300 -o "$out")
  if [[ -n "$PROXY_URL" ]]; then
    args+=(--proxy "$PROXY_URL")
  fi
  curl "${args[@]}" "$final_url"
}

verify_sha256_file() {
  local sumfile="$1"
  local target_dir="$2"
  if command -v sha256sum >/dev/null 2>&1; then
    (cd "$target_dir" && sha256sum -c "$sumfile")
  elif command -v shasum >/dev/null 2>&1; then
    (cd "$target_dir" && shasum -a 256 -c "$sumfile")
  else
    warn "sha256sum not found; skipping checksum verification"
  fi
}

install_service_and_configs() {
  local src_dir="$1"

  mkdir -p "$ETC_DIR" "$RUN_DIR"

  if [[ ! -f "${ETC_DIR}/config.yaml" ]]; then
    if [[ -f "${src_dir}/config.example.yaml" ]]; then
      install -m 0640 "${src_dir}/config.example.yaml" "${ETC_DIR}/config.yaml"
      log "Created ${ETC_DIR}/config.yaml (edit upstream.host and primary_tunnels before starting)"
    else
      warn "config.example.yaml not found in ${src_dir}; create ${ETC_DIR}/config.yaml manually"
    fi
  else
    log "Preserving existing ${ETC_DIR}/config.yaml"
  fi

  if [[ ! -f "${ETC_DIR}/configs.txt" ]]; then
    if [[ -f "${src_dir}/configs.example.txt" ]]; then
      install -m 0640 "${src_dir}/configs.example.txt" "${ETC_DIR}/configs.txt"
      log "Created ${ETC_DIR}/configs.txt (add your Tier 2 V2Ray share links here)"
    else
      touch "${ETC_DIR}/configs.txt"
      chmod 0640 "${ETC_DIR}/configs.txt"
    fi
  else
    log "Preserving existing ${ETC_DIR}/configs.txt"
  fi

  if [[ -f "${src_dir}/nginx.example.conf" && ! -f "${ETC_DIR}/nginx.example.conf" ]]; then
    install -m 0644 "${src_dir}/nginx.example.conf" "${ETC_DIR}/nginx.example.conf"
  fi

  if [[ -f "${src_dir}/sub-ha.service" ]]; then
    install -m 0644 "${src_dir}/sub-ha.service" "$SERVICE_PATH"
  else
    cat > "$SERVICE_PATH" <<'EOF'
[Unit]
Description=sub-ha High-Availability Subscription, Bot & API Reverse Proxy
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=/usr/local/bin/sub-ha -config /etc/sub-ha/config.yaml
Restart=always
RestartSec=2s
LimitNOFILE=65535
RuntimeDirectory=sub-ha
RuntimeDirectoryMode=0755
NoNewPrivileges=true
ProtectSystem=strict
ReadWritePaths=/run/sub-ha /etc/sub-ha
PrivateTmp=true

[Install]
WantedBy=multi-user.target
EOF
    chmod 0644 "$SERVICE_PATH"
  fi

  if command -v systemctl >/dev/null 2>&1; then
    systemctl daemon-reload
    systemctl enable sub-ha.service >/dev/null 2>&1 || true
    if systemctl is-active --quiet sub-ha.service; then
      log "Restarting running sub-ha.service..."
      systemctl restart sub-ha.service
    else
      log "Systemd unit installed. Validate and start with:"
      log "  sub-ha validate -config /etc/sub-ha/config.yaml"
      log "  systemctl start sub-ha"
    fi
  else
    warn "systemctl not detected; run sub-ha manually: ${BIN_DIR}/sub-ha -config ${ETC_DIR}/config.yaml"
  fi
}

do_offline_install() {
  local src="${OFFLINE_SOURCE:-$(pwd)}"
  local tmpdir=""
  local bundle_dir=""

  if [[ -f "$src" ]]; then
    tmpdir="$(mktemp -d)"
    trap 'rm -rf "$tmpdir"' EXIT
    log "Extracting offline bundle ${src}..."
    tar -xzf "$src" -C "$tmpdir"
    if [[ -d "${tmpdir}/sub-ha-offline" ]]; then
      bundle_dir="${tmpdir}/sub-ha-offline"
    else
      bundle_dir="$tmpdir"
    fi
  elif [[ -d "$src" ]]; then
    bundle_dir="$src"
  else
    die "Offline source not found: ${src}"
  fi

  [[ -f "${bundle_dir}/sub-ha" ]] || die "Offline bundle missing 'sub-ha' binary in ${bundle_dir}"
  [[ -f "${bundle_dir}/xray" ]]   || die "Offline bundle missing 'xray' binary in ${bundle_dir}"

  if [[ -f "${bundle_dir}/SHA256SUMS" ]]; then
    log "Verifying bundled SHA256SUMS (offline, zero network calls)..."
    verify_sha256_file "${bundle_dir}/SHA256SUMS" "$bundle_dir"
  fi

  log "Installing binaries to ${BIN_DIR}..."
  install -m 0755 "${bundle_dir}/sub-ha" "${BIN_DIR}/sub-ha"
  install -m 0755 "${bundle_dir}/xray" "${BIN_DIR}/xray"

  install_service_and_configs "$bundle_dir"
  log "Offline installation complete!"
}

do_online_install() {
  command -v curl >/dev/null 2>&1 || die "curl is required for online installation"
  command -v unzip >/dev/null 2>&1 || die "unzip is required to extract Xray-core in online mode"

  local arch
  arch="$(detect_arch)"
  log "Detected architecture: linux/${arch}"

  local tmpdir
  tmpdir="$(mktemp -d)"
  trap 'rm -rf "$tmpdir"' EXIT

  local base_url
  if [[ "$SUBHA_VERSION" == "latest" ]]; then
    base_url="https://github.com/${REPO}/releases/latest/download"
  else
    base_url="https://github.com/${REPO}/releases/download/${SUBHA_VERSION}"
  fi

  local subha_asset="sub-ha-linux-${arch}"
  log "Downloading ${subha_asset}..."
  curl_fetch "${base_url}/${subha_asset}" "${tmpdir}/${subha_asset}"

  log "Downloading SHA256SUMS..."
  if curl_fetch "${base_url}/SHA256SUMS" "${tmpdir}/SHA256SUMS"; then
    grep " ${subha_asset}$" "${tmpdir}/SHA256SUMS" > "${tmpdir}/subha.sha256" || true
    if [[ -s "${tmpdir}/subha.sha256" ]]; then
      verify_sha256_file "${tmpdir}/subha.sha256" "$tmpdir"
    fi
  else
    warn "Could not download SHA256SUMS; continuing without checksum verification"
  fi

  local xray_zip
  case "$arch" in
    amd64) xray_zip="Xray-linux-64.zip" ;;
    arm64) xray_zip="Xray-linux-arm64-v8a.zip" ;;
  esac

  log "Downloading Xray-core ${XRAY_VERSION} (${xray_zip})..."
  curl_fetch "https://github.com/XTLS/Xray-core/releases/download/${XRAY_VERSION}/${xray_zip}" "${tmpdir}/${xray_zip}"
  unzip -q -o "${tmpdir}/${xray_zip}" xray -d "${tmpdir}/xray-extract"

  install -m 0755 "${tmpdir}/${subha_asset}" "${BIN_DIR}/sub-ha"
  install -m 0755 "${tmpdir}/xray-extract/xray" "${BIN_DIR}/xray"

  # Use local repo templates if running from a cloned repository; otherwise fetch raw templates.
  local script_dir
  script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
  if [[ -f "${script_dir}/configs/config.example.yaml" ]]; then
    cp "${script_dir}/configs/config.example.yaml" "${tmpdir}/config.example.yaml"
    cp "${script_dir}/configs/configs.example.txt" "${tmpdir}/configs.example.txt"
    cp "${script_dir}/configs/nginx.example.conf" "${tmpdir}/nginx.example.conf"
    [[ -f "${script_dir}/deploy/sub-ha.service" ]] && cp "${script_dir}/deploy/sub-ha.service" "${tmpdir}/sub-ha.service"
  else
    local raw_base="https://raw.githubusercontent.com/${REPO}/main"
    curl_fetch "${raw_base}/configs/config.example.yaml" "${tmpdir}/config.example.yaml" || true
    curl_fetch "${raw_base}/configs/configs.example.txt" "${tmpdir}/configs.example.txt" || true
    curl_fetch "${raw_base}/configs/nginx.example.conf" "${tmpdir}/nginx.example.conf" || true
    curl_fetch "${raw_base}/deploy/sub-ha.service" "${tmpdir}/sub-ha.service" || true
  fi

  install_service_and_configs "$tmpdir"
  log "Online installation complete!"
}

do_uninstall() {
  if command -v systemctl >/dev/null 2>&1; then
    systemctl stop sub-ha.service >/dev/null 2>&1 || true
    systemctl disable sub-ha.service >/dev/null 2>&1 || true
  fi

  rm -f "$SERVICE_PATH" "${BIN_DIR}/sub-ha"
  if command -v systemctl >/dev/null 2>&1; then
    systemctl daemon-reload
  fi

  if [[ "$PURGE_CONFIGS" -eq 1 ]]; then
    rm -rf "$ETC_DIR" "$RUN_DIR"
    log "Removed sub-ha binary, service, and ${ETC_DIR}"
  else
    log "Removed sub-ha binary and service (preserved ${ETC_DIR} and ${BIN_DIR}/xray; pass --purge to delete configs)"
  fi
}

# Parse CLI flags
while [[ $# -gt 0 ]]; do
  case "$1" in
    --offline)
      OFFLINE_MODE=1
      if [[ $# -gt 1 && "${2}" != -* ]]; then
        OFFLINE_SOURCE="$2"
        shift
      fi
      ;;
    --proxy)
      [[ $# -gt 1 ]] || die "--proxy requires a URL"
      PROXY_URL="$2"
      shift
      ;;
    --mirror)
      [[ $# -gt 1 ]] || die "--mirror requires a prefix URL"
      MIRROR_PREFIX="$2"
      shift
      ;;
    --repo)
      [[ $# -gt 1 ]] || die "--repo requires OWNER/REPO"
      REPO="$2"
      shift
      ;;
    --version)
      [[ $# -gt 1 ]] || die "--version requires a release tag"
      SUBHA_VERSION="$2"
      shift
      ;;
    --xray-version)
      [[ $# -gt 1 ]] || die "--xray-version requires a release tag"
      XRAY_VERSION="$2"
      shift
      ;;
    --uninstall)
      UNINSTALL_MODE=1
      ;;
    --purge)
      PURGE_CONFIGS=1
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      die "Unknown option: $1 (run with --help)"
      ;;
  esac
  shift
done

require_root "$@"

if [[ "$UNINSTALL_MODE" -eq 1 ]]; then
  do_uninstall
elif [[ "$OFFLINE_MODE" -eq 1 ]]; then
  do_offline_install
else
  do_online_install
fi
