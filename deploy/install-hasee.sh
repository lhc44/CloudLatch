#!/usr/bin/env bash
# One-shot installer for Hasee Homelab (/data/apps/cloudlatch, zero SSD usage)
set -euo pipefail

APP_DIR="/data/apps/cloudlatch"
SRC_DIR="$(cd "$(dirname "$0")/.." && pwd)"

echo "[1/5] Preparing ${APP_DIR} on 500GB /data disk..."
mkdir -p "${APP_DIR}/data/downloads"

echo "[2/5] Installing pre-built single binaries..."
cp -f "${SRC_DIR}/dist/cloudlatch-server-linux-amd64" "${APP_DIR}/cloudlatch-server"
chmod +x "${APP_DIR}/cloudlatch-server"
cp -f "${SRC_DIR}/dist/cloudlatch-agent-android-arm64" "${APP_DIR}/data/downloads/" || true
cp -f "${SRC_DIR}/dist/cloudlatch-cli-"* "${APP_DIR}/data/downloads/" || true

echo "[3/5] Ensuring adb and scrcpy-server v4.0 are ready..."
if ! command -v adb >/dev/null 2>&1; then
  sudo apt-get update && sudo apt-get install -y android-tools-adb
fi
SCRCPY_JAR="${APP_DIR}/data/scrcpy-server-v4.0"
if [ ! -f "${SCRCPY_JAR}" ]; then
  echo "Downloading scrcpy-server v4.0 via local Xray proxy (if available)..."
  HTTP_PROXY=http://127.0.0.1:10808 HTTPS_PROXY=http://127.0.0.1:10808 \
    curl -fL "https://github.com/Genymobile/scrcpy/releases/download/v4.0/scrcpy-server-v4.0" -o "${SCRCPY_JAR}" \
    || curl -fL "https://github.com/Genymobile/scrcpy/releases/download/v4.0/scrcpy-server-v4.0" -o "${SCRCPY_JAR}"
fi

echo "[4/5] Installing systemd service (MemoryMax=512M)..."
sudo cp -f "${SRC_DIR}/deploy/cloudlatch.service" /etc/systemd/system/cloudlatch.service
sudo systemctl daemon-reload
sudo systemctl enable --now cloudlatch

echo "[5/5] Installing Nginx SSO site (127.0.0.1:8791 -> 8790)..."
sudo cp -f "${SRC_DIR}/deploy/nginx-homelab-sso.conf" /etc/nginx/sites-available/cloudlatch
sudo ln -sf /etc/nginx/sites-available/cloudlatch /etc/nginx/sites-enabled/cloudlatch
sudo nginx -t && sudo systemctl reload nginx

echo ""
echo "CloudLatch deployed successfully!"
echo "Next steps:"
echo "  1) In Cloudflare Tunnel (shenzhou), add public hostname:"
echo "     phone.spacesi.dpdns.org -> http://127.0.0.1:8791"
echo "  2) Add 'cloudlatch' permission & card to /opt/homelab-portal/server.py & index.html, then restart homelab-portal."
