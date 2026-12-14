package adb

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/lhc44/CloudLatch/internal/proto"
	"github.com/lhc44/CloudLatch/internal/store"
	"github.com/lhc44/CloudLatch/internal/tunnel"
)

type PhoneStatus struct {
	BatteryLevel int     `json:"battery_level"`
	Charging     bool    `json:"charging"`
	TempC        float64 `json:"temp_c"`
	ScreenOn     bool    `json:"screen_on"`
	Locked       bool    `json:"locked"`
}

type ActiveADBSession struct {
	ID          string
	DeviceID    string
	Fingerprint string
	Hostname    string
	RemoteIP    string
	StartedAt   int64
	cancel      context.CancelFunc
}

type ActiveADBSessionInfo struct {
	ID          string `json:"id"`
	DeviceID    string `json:"device_id"`
	Fingerprint string `json:"fingerprint"`
	Hostname    string `json:"hostname"`
	Alias       string `json:"alias,omitempty"`
	RemoteIP    string `json:"remote_ip,omitempty"`
	StartedAt   int64  `json:"started_at"`
}

type Manager struct {
	ADBBin      string
	ADBPort     int
	KeyPath     string
	ScrcpyJar   string
	Store       *store.Store
	Hub         *tunnel.Hub
	OnEvent     func(kind string, payload any)

	mu              sync.Mutex
	activeSessions  map[string]*ActiveADBSession
	connectedSerial map[string]string
	warmShells      map[string]*warmShell
	uiDaemons       map[string]*uiDaemon
}

func NewManager(adbBin string, adbPort int, dataDir, scrcpyJar string, st *store.Store, hub *tunnel.Hub, onEvent func(string, any)) *Manager {
	if adbBin == "" {
		if p, err := exec.LookPath("adb"); err == nil {
			adbBin = p
		} else {
			adbBin = "adb"
		}
	}
	if adbPort <= 0 {
		adbPort = 15037
	}
	keyPath := filepath.Join(dataDir, "adbkey")
	m := &Manager{
		ADBBin:          adbBin,
		ADBPort:         adbPort,
		KeyPath:         keyPath,
		ScrcpyJar:       scrcpyJar,
		Store:           st,
		Hub:             hub,
		OnEvent:         onEvent,
		activeSessions:  map[string]*ActiveADBSession{},
		connectedSerial: map[string]string{},
		warmShells:      map[string]*warmShell{},
		uiDaemons:       map[string]*uiDaemon{},
	}
	go m.warmShellWatchdog()
	go m.uiDaemonWatchdog()
	return m
}

func (m *Manager) ADBAvailable() bool {
	_, err := exec.LookPath(m.ADBBin)
	return err == nil
}

func (m *Manager) BaseArgs(serial string) []string {
	args := []string{m.ADBBin, "-P", strconv.Itoa(m.ADBPort)}
	if serial != "" {
		args = append(args, "-s", serial)
	}
	return args
}

func (m *Manager) Env() []string {
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "ADB_SERVER_SOCKET=") ||
			strings.HasPrefix(kv, "ANDROID_ADB_SERVER_ADDRESS=") ||
			strings.HasPrefix(kv, "ANDROID_ADB_SERVER_PORT=") ||
			strings.HasPrefix(kv, "ANDROID_SERIAL=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "ADB_VENDOR_KEYS="+m.KeyPath)
	return env
}

func (m *Manager) runADB(timeout time.Duration, serial string, args ...string) (string, error) {
	base := m.BaseArgs(serial)
	full := append(base[1:], args...)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, base[0], full...)
	cmd.Env = m.Env()
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("adb %v failed: %w (%s)", args, err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// EnsureConnected connects the isolated ADB server to the device's loopback tunnel address.
func (m *Manager) EnsureConnected(deviceID string) (string, error) {
	dev, ok := m.Store.GetDevice(deviceID)
	if !ok {
		return "", store.ErrNotFound
	}
	if dev.Paused {
		return "", tunnel.ErrDevicePaused
	}
	sess, err := m.Hub.Get(deviceID)
	if err != nil {
		return "", err
	}
	serial := sess.LoopbackAddr
	m.mu.Lock()
	cached := m.connectedSerial[deviceID]
	m.mu.Unlock()
	if cached == serial {
		return serial, nil
	}
	out, err := m.runADB(8*time.Second, "", "connect", serial)
	if err != nil {
		return "", err
	}
	if strings.Contains(out, "failed") || strings.Contains(out, "refused") {
		return "", fmt.Errorf("无法连接手机 ADB: %s", strings.TrimSpace(out))
	}
	m.mu.Lock()
	m.connectedSerial[deviceID] = serial
	m.mu.Unlock()
	return serial, nil
}

func (m *Manager) invalidateSerial(deviceID string) {
	m.mu.Lock()
	delete(m.connectedSerial, deviceID)
	m.mu.Unlock()
}

func (m *Manager) DisconnectADB(serial string) {
	if serial == "" {
		return
	}
	m.mu.Lock()
	for k, v := range m.connectedSerial {
		if v == serial {
			delete(m.connectedSerial, k)
		}
	}
	m.mu.Unlock()
	_, _ = m.runADB(3*time.Second, "", "disconnect", serial)
}

// ReauthDevice resets the isolated ADB transport for a device and reconnects to re-trigger
// the Android USB debugging authorization prompt if the user previously dismissed it.
func (m *Manager) ReauthDevice(deviceID string) (bool, string, error) {
	dev, ok := m.Store.GetDevice(deviceID)
	if !ok {
		return false, "", store.ErrNotFound
	}
	if dev.Paused {
		return false, "", tunnel.ErrDevicePaused
	}
	sess, err := m.Hub.Get(deviceID)
	if err != nil {
		return false, "", err
	}
	serial := sess.LoopbackAddr
	m.CloseWarmShell(deviceID)
	m.CloseUIDaemon(deviceID)
	m.invalidateSerial(deviceID)
	_, _ = m.runADB(4*time.Second, "", "disconnect")
	_, _ = m.runADB(4*time.Second, "", "kill-server")
	_, _ = m.runADB(6*time.Second, "", "start-server")
	out, connErr := m.runADB(8*time.Second, "", "connect", serial)
	if connErr != nil || strings.Contains(out, "failed to authenticate") || strings.Contains(out, "unauthorized") {
		return false, "已重新触发手机端 USB 调试授权弹窗，请在手机屏幕勾选「一律允许」并点击确定", nil
	}
	devOut, _ := m.runADB(4*time.Second, "", "devices")
	for _, line := range strings.Split(devOut, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), serial) {
			if strings.Contains(line, "unauthorized") {
				return false, "已重新触发手机端 USB 调试授权弹窗，请在手机屏幕勾选「一律允许」并点击确定", nil
			}
			if strings.Contains(line, "\tdevice") || strings.HasSuffix(strings.TrimSpace(line), " device") {
				return true, "ADB 已授权就绪，可直接开启投屏与控制", nil
			}
		}
	}
	return false, "已重置 ADB 连接，请查看手机屏幕是否弹出调试授权提示", nil
}

var allowedKeys = map[string]string{
	"wake":  "KEYCODE_WAKEUP",
	"sleep": "KEYCODE_SLEEP",
	"back":  "KEYCODE_BACK",
	"home":  "KEYCODE_HOME",
}

func (m *Manager) SendKey(deviceID, key string) error {
	code, ok := allowedKeys[key]
	if !ok {
		return errors.New("不支持的快捷按键")
	}
	serial, err := m.EnsureConnected(deviceID)
	if err != nil {
		return err
	}
	_, err = m.runADB(10*time.Second, serial, "shell", "input", "keyevent", code)
	return err
}

func (m *Manager) ExecShell(deviceID string, timeout time.Duration, command string) (string, error) {
	serial, err := m.EnsureConnected(deviceID)
	if err != nil {
		return "", err
	}
	out, err := m.runADB(timeout, serial, "shell", command)
	if err != nil {
		m.invalidateSerial(deviceID)
	}
	return out, err
}

func (m *Manager) ExecRaw(deviceID string, timeout time.Duration, args ...string) ([]byte, error) {
	serial, err := m.EnsureConnected(deviceID)
	if err != nil {
		return nil, err
	}
	base := m.BaseArgs(serial)
	full := append(base[1:], args...)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, base[0], full...)
	cmd.Env = m.Env()
	out, err := cmd.Output()
	if err != nil {
		m.invalidateSerial(deviceID)
		return nil, fmt.Errorf("adb %v failed: %w", args, err)
	}
	return out, nil
}

var (
	reLevel   = regexp.MustCompile(`level:\s*(\d+)`)
	reTemp    = regexp.MustCompile(`temperature:\s*(\d+)`)
	reStatus  = regexp.MustCompile(`status:\s*(\d+)`)
	reAwake   = regexp.MustCompile(`mWakefulness=(Awake|Dreaming)`)
	reScreen  = regexp.MustCompile(`Display Power: state=ON`)
	reLock    = regexp.MustCompile(`mDreamingLockscreen=true|isStatusBarKeyguard=true|mShowingLockscreen=true`)
)

func (m *Manager) QueryPhoneStatus(deviceID string) (PhoneStatus, error) {
	serial, err := m.EnsureConnected(deviceID)
	if err != nil {
		return PhoneStatus{}, err
	}
	var st PhoneStatus
	if bat, err := m.runADB(6*time.Second, serial, "shell", "dumpsys battery"); err == nil {
		if m1 := reLevel.FindStringSubmatch(bat); len(m1) == 2 {
			st.BatteryLevel, _ = strconv.Atoi(m1[1])
		}
		if m2 := reTemp.FindStringSubmatch(bat); len(m2) == 2 {
			if t, e := strconv.Atoi(m2[1]); e == nil {
				st.TempC = float64(t) / 10.0
			}
		}
		if m3 := reStatus.FindStringSubmatch(bat); len(m3) == 2 {
			st.Charging = m3[1] == "2" || m3[1] == "5"
		}
	}
	if pwr, err := m.runADB(6*time.Second, serial, "shell", "dumpsys power"); err == nil {
		st.ScreenOn = reAwake.MatchString(pwr) || reScreen.MatchString(pwr)
	}
	if win, err := m.runADB(6*time.Second, serial, "shell", "dumpsys window policy"); err == nil {
		st.Locked = reLock.MatchString(win)
	}
	return st, nil
}

func (m *Manager) KickVisitor(fingerprint string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, s := range m.activeSessions {
		if s.Fingerprint == fingerprint {
			s.cancel()
			delete(m.activeSessions, id)
		}
	}
}

func (m *Manager) KickDeviceADB(deviceID string) {
	m.CloseWarmShell(deviceID)
	m.CloseUIDaemon(deviceID)
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, s := range m.activeSessions {
		if s.DeviceID == deviceID {
			s.cancel()
			delete(m.activeSessions, id)
		}
	}
}

func (m *Manager) ActiveCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.activeSessions)
}

func (m *Manager) ListActiveSessions() []ActiveADBSessionInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]ActiveADBSessionInfo, 0, len(m.activeSessions))
	for _, s := range m.activeSessions {
		out = append(out, ActiveADBSessionInfo{
			ID:          s.ID,
			DeviceID:    s.DeviceID,
			Fingerprint: s.Fingerprint,
			Hostname:    s.Hostname,
			RemoteIP:    s.RemoteIP,
			StartedAt:   s.StartedAt,
		})
	}
	return out
}

// ServeADBBridge handles /ws/adb from external cloudlatch-cli over Cloudflare 443 WSS.
// Enforces Ed25519 challenge-response, web visitor approval, and real-payload idle auto-disconnect.
func (m *Manager) ServeADBBridge(ws *websocket.Conn, remoteIP string) {
	defer ws.Close()
	_ = ws.SetReadDeadline(time.Now().Add(15 * time.Second))

	_, rawHello, err := ws.ReadMessage()
	if err != nil {
		return
	}
	var hello proto.ADBHello
	if err := json.Unmarshal(rawHello, &hello); err != nil || hello.DeviceID == "" || hello.PublicKey == "" {
		_ = ws.WriteJSON(proto.ADBChallenge{Error: "无效的握手请求"})
		return
	}
	pub, err := proto.ParsePublicKey(hello.PublicKey)
	if err != nil {
		_ = ws.WriteJSON(proto.ADBChallenge{Error: "无效的 Ed25519 公钥"})
		return
	}
	dev, ok := m.Store.GetDevice(hello.DeviceID)
	if !ok {
		_ = ws.WriteJSON(proto.ADBChallenge{Error: "设备不存在"})
		return
	}
	if dev.Paused || !dev.ADBEnabled {
		_ = ws.WriteJSON(proto.ADBChallenge{Error: "该设备已暂停或未开启外部 ADB 接入"})
		return
	}

	nonce := make([]byte, 32)
	_, _ = rand.Read(nonce)
	if err := ws.WriteJSON(proto.ADBChallenge{Nonce: base64.StdEncoding.EncodeToString(nonce)}); err != nil {
		return
	}

	_, rawProof, err := ws.ReadMessage()
	if err != nil {
		return
	}
	var proof proto.ADBAuthProof
	if err := json.Unmarshal(rawProof, &proof); err != nil {
		return
	}
	sig, err := base64.StdEncoding.DecodeString(proof.Signature)
	if err != nil || !ed25519.Verify(pub, nonce, sig) {
		_ = ws.WriteJSON(proto.ADBAuthResult{Status: "rejected", Message: "Ed25519 签名校验失败"})
		return
	}

	fp := proto.KeyFingerprint(pub)
	host := strings.TrimSpace(hello.Hostname)
	if host == "" {
		host = "unknown-host"
	}
	vis, isNew, err := m.Store.UpsertVisitorRequest(hello.DeviceID, fp, hello.PublicKey, host, remoteIP)
	if err != nil {
		_ = ws.WriteJSON(proto.ADBAuthResult{Status: "error", Message: "保存访客记录失败"})
		return
	}
	if isNew && m.OnEvent != nil {
		m.OnEvent("visitor_pending", vis)
	}

	if vis.Status != "approved" {
		msg := "已提交连接申请，请在 CloudLatch 控制台批准后重新连接"
		if vis.Status == "revoked" {
			msg = "该设备指纹已被管理员撤销访问权限"
		}
		_ = ws.WriteJSON(proto.ADBAuthResult{
			Status:      vis.Status,
			Message:     msg,
			Fingerprint: fp,
		})
		return
	}

	agentSess, err := m.Hub.Get(hello.DeviceID)
	if err != nil {
		_ = ws.WriteJSON(proto.ADBAuthResult{Status: "error", Message: "目标手机当前离线", Fingerprint: fp})
		return
	}

	stream, err := agentSess.OpenStream()
	if err != nil {
		_ = ws.WriteJSON(proto.ADBAuthResult{Status: "error", Message: "无法拉起手机 ADB 通道", Fingerprint: fp})
		return
	}
	defer stream.Close()

	// If approved for "once", consume the approval now.
	if vis.Mode == "once" {
		_, _ = m.Store.SetVisitorStatus(vis.ID, "revoked", "once")
	}

	idleSec := m.Store.Settings().ADBIdleTimeoutSec
	if idleSec < 15 {
		idleSec = 60
	}
	if err := ws.WriteJSON(proto.ADBAuthResult{
		Status:         "approved",
		Fingerprint:    fp,
		IdleTimeoutSec: idleSec,
	}); err != nil {
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sid := store.RandomHex(6)
	m.mu.Lock()
	m.activeSessions[sid] = &ActiveADBSession{
		ID:          sid,
		DeviceID:    hello.DeviceID,
		Fingerprint: fp,
		Hostname:    host,
		RemoteIP:    remoteIP,
		StartedAt:   time.Now().Unix(),
		cancel:      cancel,
	}
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.activeSessions, sid)
		m.mu.Unlock()
		if m.OnEvent != nil {
			m.OnEvent("adb_session_change", nil)
		}
	}()
	if m.OnEvent != nil {
		m.OnEvent("adb_session_change", nil)
	}

	var lastPayload atomic.Int64
	lastPayload.Store(time.Now().UnixNano())
	var wsWriteMu sync.Mutex

	ws.SetReadLimit(4 * 1024 * 1024)
	_ = ws.SetReadDeadline(time.Now().Add(70 * time.Second))
	ws.SetPongHandler(func(string) error {
		// Pong keeps Cloudflare alive but does NOT reset lastPayload!
		return ws.SetReadDeadline(time.Now().Add(70 * time.Second))
	})

	// Idle watchdog + 25s WSS ping loop
	go func() {
		pingTicker := time.NewTicker(25 * time.Second)
		idleTicker := time.NewTicker(2 * time.Second)
		defer pingTicker.Stop()
		defer idleTicker.Stop()
		idleDur := time.Duration(idleSec) * time.Second
		for {
			select {
			case <-ctx.Done():
				return
			case <-pingTicker.C:
				wsWriteMu.Lock()
				err := ws.WriteControl(websocket.PingMessage, []byte("ka"), time.Now().Add(5*time.Second))
				wsWriteMu.Unlock()
				if err != nil {
					cancel()
					return
				}
			case <-idleTicker.C:
				last := time.Unix(0, lastPayload.Load())
				if time.Since(last) >= idleDur {
					wsWriteMu.Lock()
					_ = ws.WriteControl(
						websocket.CloseMessage,
						websocket.FormatCloseMessage(websocket.CloseNormalClosure, "idle_timeout"),
						time.Now().Add(2*time.Second),
					)
					wsWriteMu.Unlock()
					cancel()
					return
				}
			}
		}
	}()

	// Cancel closes both ends cleanly.
	go func() {
		<-ctx.Done()
		_ = stream.Close()
		_ = ws.Close()
	}()

	var wg sync.WaitGroup
	wg.Add(2)

	// WSS -> Phone ADB stream
	go func() {
		defer wg.Done()
		defer cancel()
		for {
			msgType, data, err := ws.ReadMessage()
			if err != nil {
				return
			}
			if msgType != websocket.BinaryMessage || len(data) == 0 {
				continue
			}
			lastPayload.Store(time.Now().UnixNano())
			if _, err := stream.Write(data); err != nil {
				return
			}
		}
	}()

	// Phone ADB stream -> WSS
	go func() {
		defer wg.Done()
		defer cancel()
		buf := make([]byte, 32*1024)
		for {
			n, err := stream.Read(buf)
			if n > 0 {
				lastPayload.Store(time.Now().UnixNano())
				wsWriteMu.Lock()
				werr := ws.WriteMessage(websocket.BinaryMessage, buf[:n])
				wsWriteMu.Unlock()
				if werr != nil {
					return
				}
			}
			if err != nil {
				if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
					return
				}
				return
			}
		}
	}()

	wg.Wait()
}
