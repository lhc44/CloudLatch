package io.cloudlatch.bridge;

import android.app.Notification;
import android.app.NotificationChannel;
import android.app.NotificationManager;
import android.app.Service;
import android.content.Context;
import android.content.Intent;
import android.content.SharedPreferences;
import android.net.nsd.NsdManager;
import android.net.nsd.NsdServiceInfo;
import android.net.wifi.WifiManager;
import android.os.IBinder;
import java.io.File;

public final class BridgeService extends Service {
    static volatile String status = "未启动";

    private static final String CHANNEL_ID = "cloudlatch_bridge";
    private static final String ADB_SERVICE_TYPE = "_adb-tls-connect._tcp.";

    private NsdManager nsd;
    private NsdManager.DiscoveryListener discoveryListener;
    private WifiManager.MulticastLock multicastLock;
    private Process agentProc;
    private int currentPort = 0;
    private Profile profile;

    @Override public IBinder onBind(Intent intent) { return null; }

    @Override public int onStartCommand(Intent intent, int flags, int startId) {
        startForeground(1, buildNotification("正在初始化 443 WSS 桥接..."));
        SharedPreferences prefs = getSharedPreferences("cloudlatch", MODE_PRIVATE);
        try {
            profile = new Profile(
                prefs.getString("server", ""),
                prefs.getString("device", ""),
                prefs.getString("token", ""),
                prefs.getInt("manual_port", 0)
            );
        } catch (Exception e) {
            updateStatus("配置无效：" + e.getMessage());
            stopSelf();
            return START_NOT_STICKY;
        }

        if (profile.manualPort > 0) {
            launchAgent(profile.manualPort);
        } else {
            updateStatus("正在通过 mDNS 发现本机无线调试端口...");
            startDiscovery();
        }
        return START_STICKY;
    }

    private void startDiscovery() {
        stopDiscovery();
        try {
            WifiManager wifi = (WifiManager) getApplicationContext().getSystemService(Context.WIFI_SERVICE);
            if (wifi != null) {
                multicastLock = wifi.createMulticastLock("cloudlatch_mdns");
                multicastLock.setReferenceCounted(false);
                multicastLock.acquire();
            }
            nsd = (NsdManager) getSystemService(Context.NSD_SERVICE);
            discoveryListener = new NsdManager.DiscoveryListener() {
                @Override public void onDiscoveryStarted(String regType) {}
                @Override public void onServiceFound(NsdServiceInfo info) {
                    if (nsd == null) return;
                    nsd.resolveService(info, new NsdManager.ResolveListener() {
                        @Override public void onResolveFailed(NsdServiceInfo s, int err) {}
                        @Override public void onServiceResolved(NsdServiceInfo s) {
                            int p = s.getPort();
                            if (p >= 1024 && p <= 65535 && p != currentPort) {
                                launchAgent(p);
                            }
                        }
                    });
                }
                @Override public void onServiceLost(NsdServiceInfo info) {}
                @Override public void onDiscoveryStopped(String serviceType) {}
                @Override public void onStartDiscoveryFailed(String serviceType, int err) {
                    updateStatus("mDNS 发现失败，请手动输入无线调试端口");
                }
                @Override public void onStopDiscoveryFailed(String serviceType, int err) {}
            };
            nsd.discoverServices(ADB_SERVICE_TYPE, NsdManager.PROTOCOL_DNS_SD, discoveryListener);
        } catch (Exception e) {
            updateStatus("启动 mDNS 失败：" + e.getMessage());
        }
    }

    private synchronized void launchAgent(int port) {
        stopAgent();
        currentPort = port;
        String bin = new File(getApplicationInfo().nativeLibraryDir, "libcloudlatch_agent.so").getAbsolutePath();
        try {
            ProcessBuilder pb = new ProcessBuilder(
                bin,
                "-server", profile.server,
                "-device", profile.device,
                "-token", profile.token,
                "-target", "127.0.0.1:" + port
            );
            pb.redirectErrorStream(true);
            agentProc = pb.start();
            updateStatus("已连接 443 WSS 待机（目标端口 127.0.0.1:" + port + "）");
        } catch (Exception e) {
            updateStatus("启动 cloudlatch-agent 失败：" + e.getMessage());
        }
    }

    private synchronized void stopAgent() {
        if (agentProc != null) {
            agentProc.destroy();
            agentProc = null;
        }
        currentPort = 0;
    }

    private void stopDiscovery() {
        if (nsd != null && discoveryListener != null) {
            try { nsd.stopServiceDiscovery(discoveryListener); } catch (Exception ignored) {}
        }
        discoveryListener = null;
        if (multicastLock != null && multicastLock.isHeld()) {
            try { multicastLock.release(); } catch (Exception ignored) {}
        }
    }

    private void updateStatus(String msg) {
        status = msg;
        NotificationManager nm = (NotificationManager) getSystemService(Context.NOTIFICATION_SERVICE);
        if (nm != null) nm.notify(1, buildNotification(msg));
    }

    private Notification buildNotification(String text) {
        NotificationManager nm = (NotificationManager) getSystemService(Context.NOTIFICATION_SERVICE);
        if (nm != null && nm.getNotificationChannel(CHANNEL_ID) == null) {
            nm.createNotificationChannel(new NotificationChannel(CHANNEL_ID, "CloudLatch Bridge", NotificationManager.IMPORTANCE_LOW));
        }
        return new Notification.Builder(this, CHANNEL_ID)
            .setContentTitle("CloudLatch 无 Root 桥接")
            .setContentText(text)
            .setSmallIcon(android.R.drawable.stat_sys_data_bluetooth)
            .setOngoing(true)
            .build();
    }

    @Override public void onDestroy() {
        stopDiscovery();
        stopAgent();
        status = "已停止";
        super.onDestroy();
    }
}
