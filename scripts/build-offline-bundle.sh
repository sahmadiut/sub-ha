#!/usr/bin/env bash
set -euo pipefail

# Packages an all-in-one air-gapped offline bundle:
#   sub-ha-offline-linux-<arch>.tar.gz
# Usage:
#   ./scripts/build-offline-bundle.sh <amd64|arm64> [xray_version] [dist_dir]

ARCH="${1:-}"
XRAY_VERSION="${2:-v24.12.31}"
DIST_DIR="${3:-dist}"

if [[ "$ARCH" != "amd64" && "$ARCH" != "arm64" ]]; then
  echo "Usage: $0 <amd64|arm64> [xray_version] [dist_dir]" >&2
  exit 1
fi

case "$ARCH" in
  amd64) XRAY_ZIP="Xray-linux-64.zip" ;;
  arm64) XRAY_ZIP="Xray-linux-arm64-v8a.zip" ;;
esac

SUBHA_BIN="${DIST_DIR}/sub-ha-linux-${ARCH}"
if [[ ! -f "$SUBHA_BIN" ]]; then
  echo "Missing compiled binary: ${SUBHA_BIN}" >&2
  exit 1
fi

WORKDIR="$(mktemp -d)"
trap 'rm -rf "$WORKDIR"' EXIT

BUNDLE_ROOT="${WORKDIR}/sub-ha-offline"
mkdir -p "$BUNDLE_ROOT"

echo "[*] Downloading Xray-core ${XRAY_VERSION} (${XRAY_ZIP})..."
XRAY_URL="https://github.com/XTLS/Xray-core/releases/download/${XRAY_VERSION}/${XRAY_ZIP}"
curl -fsSL -o "${WORKDIR}/${XRAY_ZIP}" "$XRAY_URL"

echo "[*] Extracting xray binary..."
unzip -q -o "${WORKDIR}/${XRAY_ZIP}" xray -d "${WORKDIR}/xray-extract"
install -m 0755 "${WORKDIR}/xray-extract/xray" "${BUNDLE_ROOT}/xray"
install -m 0755 "$SUBHA_BIN" "${BUNDLE_ROOT}/sub-ha"

# Include installer and configuration templates when present
if [[ -f "install.sh" ]]; then
  install -m 0755 "install.sh" "${BUNDLE_ROOT}/install.sh"
fi
install -m 0644 "configs/config.example.yaml" "${BUNDLE_ROOT}/config.example.yaml"
install -m 0644 "configs/configs.example.txt" "${BUNDLE_ROOT}/configs.example.txt"
install -m 0644 "configs/nginx.example.conf" "${BUNDLE_ROOT}/nginx.example.conf"
install -m 0644 "deploy/sub-ha.service" "${BUNDLE_ROOT}/sub-ha.service"

echo "[*] Generating bundle SHA256SUMS..."
(
  cd "$BUNDLE_ROOT"
  sha256sum sub-ha xray > SHA256SUMS
)

OUT_TARBALL="${DIST_DIR}/sub-ha-offline-linux-${ARCH}.tar.gz"
tar -czf "$OUT_TARBALL" -C "$WORKDIR" "sub-ha-offline"
echo "[+] Created offline bundle: ${OUT_TARBALL}"
