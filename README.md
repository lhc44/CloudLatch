# CloudLatch

**零 VPS · 零 FRP · 纯 Cloudflare 免费 443 HTTPS/WSS 的远程 Android 调试与实时控制工作台**

`CloudLatch` 是全栈 **Go 单文件零依赖**自托管远程安卓网关。只需一条免费 Cloudflare Tunnel（443 端口），即可在浏览器中对**外地 4G / 异地 Wi-Fi 手机**进行实时投屏触控、独立摄像头预览、独立现场麦克风收音，并支持外部电脑通过轻量单文件 CLI 执行标准 `adb connect 127.0.0.1:15555`。同时兼容 **Root（Magisk）** 与 **无 Root（Android 11+ Bridge APK）** 两种手机端接入形态。

![CloudLatch Aurora Workbench](docs/screenshots/cloudlatch-aurora-desktop.png)

## 与 DroidLatch 的定位区分

| 特性 | DroidLatch | CloudLatch |
| :--- | :--- | :--- |
| **网络底座** | 公网 VPS + FRP (STCP/TLS) | **纯 Cloudflare 免费 Tunnel（全链路 443 HTTPS/WSS）** |
| **二进制形态** | Python 服务端 + Caddy + FRP | **全栈 Go 三单文件（零 CGO、内嵌前端、常驻 ~30MB 内存）** |
| **防风控断流** | 异常断网 24s 租约释放 | **Page Visibility 智能断流（前台持续播放，切后台 15s 自动断流）+ 外部 ADB 60s 无真实载荷自动断联** |
| **界面标准** | 传统管理控制台 | **Liquid Glass 液态玻璃三主题工作台（极光 / 深空 / 日间）** |

## 核心特性

1. **外地手机近零流量待机（`cloudlatch-agent`）**：静态编译 ARM64 单文件（~4.6 MB），通过 `WSS + yamux` 反连至 `/ws/agent`。平时每 30 秒仅发极小 WebSocket Ping 保活，不拉流、不占 ADB；收到指令才按需转发本机 `adbd`。
2. **纯 Go fMP4 实时媒体（零 FFmpeg）**：基于 `scrcpy 4.0` 与纯 Go H.264/AAC-LC fMP4 封装器，浏览器 MSE 原生低延迟播放：
   - **实时投屏与触控**：点击、滑动、剪贴板读写、唤醒/息屏/返回/主页、电量/温度/锁屏状态按需探测、多档及自定义超低码率。
   - **独立摄像头预览（Android 12+）**：前后切换、90° 旋转、水平镜像、独立码率、深度休眠自动唤醒重试。
   - **独立现场麦克风（Android 11+）**：仅采集现场麦克风（AAC-LC），支持**「允许后台收听」**独立开关。
3. **智能防风控断流**：
   - Web 标签页留在前台可见时持续稳定播放（纯看画面/纯听声音不会 60 秒打断），切走标签页或关闭窗口超过缓冲时间（默认 15s）自动杀掉 `scrcpy` 释放流量。
   - 外部 `adb connect` 通道默认 **60 秒无真实 ADB 数据交互自动断联**（底层 Ping 不重置计时）。
4. **外部电脑 `adb connect`（`cloudlatch-cli`）**：跨平台单文件（Windows/macOS/Linux），平时本地 `127.0.0.1:15555` 静默待机 **0 流量**；敲 `adb connect` 时按需拨号 `/ws/adb`，走 **Ed25519 公钥挑战 + 网页审批**（支持永久/单次/一键撤销）。
5. **双鉴权模式**：开源默认内置管理员密码登录（`-auth standalone`）；支持 `-auth proxy` 无缝接入反向代理统一 SSO。

<details>
<summary>查看更多界面预览（日间玻璃音视频页 / 深空移动端）</summary>

![CloudLatch Tahoe Media](docs/screenshots/cloudlatch-tahoe-media.png)
![CloudLatch Obsidian Mobile](docs/screenshots/cloudlatch-obsidian-mobile.png)

</details>

## 快速开始

### 1. 编译或从 Releases 下载单文件
```bash
make all
```
产物位于 `dist/`（或直接从 GitHub Releases 下载）：
- `cloudlatch-server-linux-amd64`（服务端，已内嵌 Liquid Glass 前端）
- `cloudlatch-agent-android-arm64`（Root 手机端 ARM64 静态二进制）
- `CloudLatch-Bridge-arm64.apk`（无 Root Android 11+ Bridge APK，由 GitHub Actions 自动构建）
- `cloudlatch-cli-{linux,windows,darwin}-*`（外部电脑端 ADB 桥接工具）

### 2. 启动服务端
将 `scrcpy-server-v4.0` 放入 `./data/scrcpy-server-v4.0`（或通过 `-scrcpy-jar` 指定），启动：
```bash
./dist/cloudlatch-server-linux-amd64 \
  -listen 127.0.0.1:8790 \
  -data ./data \
  -auth standalone \
  -public-url https://phone.example.com
```
在 Cloudflare Tunnel 中将 `phone.example.com` 指向 `http://127.0.0.1:8790`（或前置 Nginx，配置模板见 `deploy/`）。

### 3. 手机端接入（Root 与无 Root 双方案）

#### 方案 A：Root + Magisk 手机（推荐，纯 4G/Wi-Fi 全天候可用，无需 APK）
1. 推送 `cloudlatch-agent-android-arm64` 到 `/data/local/cloudlatch/cloudlatch-agent` 并赋权 `0755`。
2. 复制 `android/99-cloudlatch.sh` 到 `/data/adb/service.d/99-cloudlatch.sh`，填入你的域名、设备 ID 与 Token：
```bash
adb shell "su -c 'chmod 0755 /data/adb/service.d/99-cloudlatch.sh && sh /data/adb/service.d/99-cloudlatch.sh'"
```

#### 方案 B：无 Root 手机（Android 11+ Bridge APK）
1. 安装 `CloudLatch-Bridge-arm64.apk`（源码与打包脚本见 `android/apk/`）。
2. 在系统开发者选项中开启「无线调试」（需连接 Wi-Fi）。
3. 打开 **CloudLatch Bridge**，填入域名、设备 ID 与 Token，点击「保存并启动 443 WSS 桥接」，App 将通过 mDNS 自动发现本机无线调试端口并拉起内置的 `cloudlatch-agent`。

### 4. 外部电脑执行 `adb connect`
```bash
# 终端 1：启动按需桥接（静默 0 流量）
./cloudlatch-cli -server https://phone.example.com -device my-phone -listen 127.0.0.1:15555

# 终端 2：执行标准 adb / scrcpy（首次连接需在网页点击批准）
adb connect 127.0.0.1:15555
scrcpy -s 127.0.0.1:15555
```

## License

MIT
