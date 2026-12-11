package io.cloudlatch.bridge;

import org.json.JSONObject;

final class Profile {
    final String server;
    final String device;
    final String token;
    final int manualPort;

    Profile(String server, String device, String token, int manualPort) {
        server = server == null ? "" : server.trim();
        device = device == null ? "" : device.trim();
        token = token == null ? "" : token.trim();
        if (!server.startsWith("https://") && !server.startsWith("wss://")) {
            throw new IllegalArgumentException("服务器地址必须以 https:// 或 wss:// 开头");
        }
        if (device.isEmpty() || token.length() < 16) {
            throw new IllegalArgumentException("设备 ID 或 Token 无效");
        }
        if (manualPort != 0 && (manualPort < 1024 || manualPort > 65535)) {
            throw new IllegalArgumentException("手动无线调试端口无效");
        }
        this.server = server;
        this.device = device;
        this.token = token;
        this.manualPort = manualPort;
    }

    static Profile fromJson(String json, int manualPort) throws Exception {
        JSONObject p = new JSONObject(json);
        return new Profile(
            p.getString("server"),
            p.getString("device"),
            p.getString("token"),
            manualPort
        );
    }
}
