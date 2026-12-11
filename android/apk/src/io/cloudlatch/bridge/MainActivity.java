package io.cloudlatch.bridge;

import android.Manifest;
import android.app.Activity;
import android.content.Intent;
import android.content.SharedPreferences;
import android.content.pm.PackageManager;
import android.os.Build;
import android.os.Bundle;
import android.os.Handler;
import android.os.Looper;
import android.provider.Settings;
import android.text.InputType;
import android.view.WindowManager;
import android.widget.Button;
import android.widget.EditText;
import android.widget.LinearLayout;
import android.widget.ScrollView;
import android.widget.TextView;

public final class MainActivity extends Activity {
    private final Handler main = new Handler(Looper.getMainLooper());
    private TextView status;
    private final Runnable tick = new Runnable() {
        @Override public void run() {
            status.setText(BridgeService.status);
            main.postDelayed(this, 750);
        }
    };

    @Override public void onCreate(Bundle state) {
        super.onCreate(state);
        getWindow().addFlags(WindowManager.LayoutParams.FLAG_SECURE);
        SharedPreferences prefs = getSharedPreferences("cloudlatch", MODE_PRIVATE);

        ScrollView scroll = new ScrollView(this);
        LinearLayout page = new LinearLayout(this);
        page.setOrientation(LinearLayout.VERTICAL);
        page.setPadding(44, 48, 44, 48);
        scroll.addView(page);
        setContentView(scroll);

        TextView title = new TextView(this);
        title.setText("CloudLatch · 无 Root 桥接");
        title.setTextSize(23);
        page.addView(title);

        TextView hint = new TextView(this);
        hint.setText("Android 11+，纯 Cloudflare 443 WSS。请先在开发者选项开启「无线调试」（需连接 Wi-Fi），本应用自动发现本机无线调试端口并保持近零流量待机。");
        page.addView(hint);

        EditText server = new EditText(this);
        server.setHint("CloudLatch 域名（如 https://phone.spacesi.dpdns.org）");
        server.setSingleLine();
        server.setInputType(InputType.TYPE_CLASS_TEXT | InputType.TYPE_TEXT_VARIATION_URI);
        server.setText(prefs.getString("server", ""));
        page.addView(server);

        EditText device = new EditText(this);
        device.setHint("设备 ID（如 pixel-main）");
        device.setSingleLine();
        device.setText(prefs.getString("device", ""));
        page.addView(device);

        EditText token = new EditText(this);
        token.setHint(prefs.contains("token") ? "已保存设备 Token（留空复用）" : "粘贴设备 Token");
        token.setSingleLine();
        token.setInputType(InputType.TYPE_CLASS_TEXT | InputType.TYPE_TEXT_VARIATION_VISIBLE_PASSWORD);
        page.addView(token);

        EditText manualPort = new EditText(this);
        manualPort.setHint("可选：手动指定本机无线调试端口（留空 mDNS 自动发现）");
        manualPort.setSingleLine();
        manualPort.setInputType(InputType.TYPE_CLASS_NUMBER);
        if (prefs.getInt("manual_port", 0) != 0) {
            manualPort.setText(Integer.toString(prefs.getInt("manual_port", 0)));
        }
        page.addView(manualPort);

        Button devOpts = new Button(this);
        devOpts.setText("打开开发者选项（开启无线调试）");
        devOpts.setOnClickListener(v -> {
            try { startActivity(new Intent(Settings.ACTION_APPLICATION_DEVELOPMENT_SETTINGS)); }
            catch (Exception e) { startActivity(new Intent(Settings.ACTION_SETTINGS)); }
        });
        page.addView(devOpts);

        Button startBtn = new Button(this);
        startBtn.setText("保存并启动 443 WSS 桥接");
        page.addView(startBtn);

        Button stopBtn = new Button(this);
        stopBtn.setText("停止桥接");
        page.addView(stopBtn);

        status = new TextView(this);
        status.setPadding(0, 24, 0, 0);
        page.addView(status);

        startBtn.setOnClickListener(v -> {
            try {
                String tok = token.getText().toString().trim();
                if (tok.isEmpty()) tok = prefs.getString("token", "");
                String mp = manualPort.getText().toString().trim();
                int port = mp.isEmpty() ? 0 : Integer.parseInt(mp);
                Profile p = new Profile(server.getText().toString(), device.getText().toString(), tok, port);
                prefs.edit()
                    .putString("server", p.server)
                    .putString("device", p.device)
                    .putString("token", p.token)
                    .putInt("manual_port", p.manualPort)
                    .apply();
                token.setText("");
                if (Build.VERSION.SDK_INT >= 33 &&
                    checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED) {
                    requestPermissions(new String[]{Manifest.permission.POST_NOTIFICATIONS}, 1);
                }
                startForegroundService(new Intent(this, BridgeService.class));
            } catch (Exception e) {
                BridgeService.status = "配置错误：" + e.getMessage();
            }
        });

        stopBtn.setOnClickListener(v -> stopService(new Intent(this, BridgeService.class)));
    }

    @Override protected void onResume() { super.onResume(); main.post(tick); }
    @Override protected void onPause() { main.removeCallbacks(tick); super.onPause(); }
}
