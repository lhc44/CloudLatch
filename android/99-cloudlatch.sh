#!/system/bin/sh
# CloudLatch Magisk service.d auto-start script (Root Android)
# Copy to /data/adb/service.d/99-cloudlatch.sh && chmod 0755 /data/adb/service.d/99-cloudlatch.sh

while [ "$(getprop sys.boot_completed)" != "1" ]; do sleep 2; done
sleep 10

SERVER_URL="https://phone.spacesi.dpdns.org"
DEVICE_ID="my-phone"
DEVICE_TOKEN="REPLACE_WITH_DEVICE_TOKEN"
ADB_PORT="5555"

if [ "$(getprop service.adb.tcp.port)" != "$ADB_PORT" ]; then
  setprop service.adb.tcp.port "$ADB_PORT"
  stop adbd
  start adbd
fi

[ -w /sys/power/wake_lock ] && echo "cloudlatch_agent" > /sys/power/wake_lock 2>/dev/null

pkill -f "/data/local/cloudlatch/cloudlatch-agent" 2>/dev/null
nohup /data/local/cloudlatch/cloudlatch-agent \
  -server "$SERVER_URL" \
  -device "$DEVICE_ID" \
  -token "$DEVICE_TOKEN" \
  -target "127.0.0.1:${ADB_PORT}" >/dev/null 2>&1 &
