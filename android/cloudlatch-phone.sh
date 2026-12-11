#!/system/bin/sh
# CloudLatch Root Android daemon script (Zero-FRP, Pure Cloudflare 443 WSS)
# Place cloudlatch-agent-android-arm64 at /data/local/cloudlatch/cloudlatch-agent
# Usage: SERVER_URL="https://phone.example.com" DEVICE_ID="my-phone" DEVICE_TOKEN="..." sh cloudlatch-phone.sh

set -eu

DIR="/data/local/cloudlatch"
BIN="${DIR}/cloudlatch-agent"
SERVER_URL="${SERVER_URL:-}"
DEVICE_ID="${DEVICE_ID:-}"
DEVICE_TOKEN="${DEVICE_TOKEN:-}"
ADB_PORT="${ADB_PORT:-5555}"

if [ -z "$SERVER_URL" ] || [ -z "$DEVICE_ID" ] || [ -z "$DEVICE_TOKEN" ]; then
  echo "Usage: SERVER_URL=... DEVICE_ID=... DEVICE_TOKEN=... sh $0"
  exit 1
fi

# Ensure adbd listens on loopback/TCP port
if [ "$(getprop service.adb.tcp.port)" != "$ADB_PORT" ]; then
  setprop service.adb.tcp.port "$ADB_PORT"
  stop adbd
  start adbd
fi

# Optional kernel wakelock to keep 4G/Wi-Fi standby heartbeat reliable
if [ -w /sys/power/wake_lock ]; then
  echo "cloudlatch_agent" > /sys/power/wake_lock 2>/dev/null || true
fi

chmod 0755 "$BIN"
exec "$BIN" \
  -server "$SERVER_URL" \
  -device "$DEVICE_ID" \
  -token "$DEVICE_TOKEN" \
  -target "127.0.0.1:${ADB_PORT}"
