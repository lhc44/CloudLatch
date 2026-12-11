package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/lhc44/CloudLatch/internal/proto"
)

const cliVersion = "1.0.0"

func loadOrCreateKey(path string) (ed25519.PrivateKey, error) {
	if raw, err := os.ReadFile(path); err == nil {
		dec, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
		if err == nil && len(dec) == ed25519.PrivateKeySize {
			return ed25519.PrivateKey(dec), nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	enc := base64.StdEncoding.EncodeToString(priv)
	if err := os.WriteFile(path, []byte(enc+"\n"), 0o600); err != nil {
		return nil, err
	}
	return priv, nil
}

func buildADBWSURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = "/ws/adb"
	}
	return u.String(), nil
}

func handleLocalConn(local net.Conn, wsURL, deviceID, hostname string, priv ed25519.PrivateKey) {
	defer local.Close()
	pub := priv.Public().(ed25519.PublicKey)

	dialer := websocket.Dialer{HandshakeTimeout: 15 * time.Second}
	hdr := http.Header{"User-Agent": []string{"CloudLatch-CLI/" + cliVersion}}
	ws, _, err := dialer.Dial(wsURL, hdr)
	if err != nil {
		log.Printf("[adb-cli] 无法连接网关 %s: %v", wsURL, err)
		return
	}
	defer ws.Close()

	hello := proto.ADBHello{
		DeviceID:  deviceID,
		PublicKey: base64.StdEncoding.EncodeToString(pub),
		Hostname:  hostname,
		CLIVer:    cliVersion,
	}
	if err := ws.WriteJSON(hello); err != nil {
		log.Printf("[adb-cli] 发送握手失败: %v", err)
		return
	}

	_ = ws.SetReadDeadline(time.Now().Add(15 * time.Second))
	_, rawChal, err := ws.ReadMessage()
	if err != nil {
		log.Printf("[adb-cli] 读取挑战失败: %v", err)
		return
	}
	var chal proto.ADBChallenge
	if err := json.Unmarshal(rawChal, &chal); err != nil || chal.Error != "" {
		log.Printf("[adb-cli] 网关拒绝: %s", chal.Error)
		return
	}
	nonce, err := base64.StdEncoding.DecodeString(chal.Nonce)
	if err != nil {
		log.Printf("[adb-cli] 无效挑战 nonce")
		return
	}
	sig := ed25519.Sign(priv, nonce)
	if err := ws.WriteJSON(proto.ADBAuthProof{
		Signature: base64.StdEncoding.EncodeToString(sig),
	}); err != nil {
		log.Printf("[adb-cli] 发送签名失败: %v", err)
		return
	}

	_, rawRes, err := ws.ReadMessage()
	if err != nil {
		log.Printf("[adb-cli] 读取审批结果失败: %v", err)
		return
	}
	var res proto.ADBAuthResult
	if err := json.Unmarshal(rawRes, &res); err != nil {
		log.Printf("[adb-cli] 解析结果失败: %v", err)
		return
	}
	if res.Status != "approved" {
		log.Printf("[adb-cli] 状态=%s 指纹=%s 提示=%s", res.Status, res.Fingerprint, res.Message)
		return
	}

	log.Printf("[adb-cli] 已连通设备 %s (空闲 %ds 无 ADB 交互将自动断联)", deviceID, res.IdleTimeoutSec)
	_ = ws.SetReadDeadline(time.Time{})

	var wsWriteMu sync.Mutex
	ws.SetPingHandler(func(appData string) error {
		wsWriteMu.Lock()
		defer wsWriteMu.Unlock()
		return ws.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(5*time.Second))
	})

	var wg sync.WaitGroup
	wg.Add(2)

	// Local TCP (adb) -> WSS
	go func() {
		defer wg.Done()
		buf := make([]byte, 32*1024)
		for {
			n, err := local.Read(buf)
			if n > 0 {
				wsWriteMu.Lock()
				werr := ws.WriteMessage(websocket.BinaryMessage, buf[:n])
				wsWriteMu.Unlock()
				if werr != nil {
					return
				}
			}
			if err != nil {
				_ = ws.Close()
				return
			}
		}
	}()

	// WSS -> Local TCP (adb)
	go func() {
		defer wg.Done()
		for {
			msgType, data, err := ws.ReadMessage()
			if err != nil {
				if ce, ok := err.(*websocket.CloseError); ok && ce.Text == "idle_timeout" {
					log.Printf("[adb-cli] 已因空闲 %ds 自动断开，下次执行 adb 命令时将自动重连", res.IdleTimeoutSec)
				}
				_ = local.Close()
				return
			}
			if msgType != websocket.BinaryMessage || len(data) == 0 {
				continue
			}
			if _, err := local.Write(data); err != nil {
				_ = ws.Close()
				return
			}
		}
	}()

	wg.Wait()
	log.Printf("[adb-cli] 本地连接已关闭，回到静默待机 (0 流量)")
}

func main() {
	serverURL := flag.String("server", "", "CloudLatch server URL (e.g. https://phone.spacesi.dpdns.org)")
	deviceID := flag.String("device", "", "Target device ID")
	listenAddr := flag.String("listen", "127.0.0.1:15555", "Local TCP listen address for adb connect")
	keyPath := flag.String("key", "", "Path to Ed25519 identity key (default ~/.cloudlatch/id_ed25519)")
	hostname := flag.String("name", "", "Display hostname for admin approval")
	flag.Parse()

	if *serverURL == "" || *deviceID == "" {
		log.Fatal("usage: cloudlatch-cli -server https://your-domain -device <id> [-listen 127.0.0.1:15555]")
	}
	wsURL, err := buildADBWSURL(*serverURL)
	if err != nil {
		log.Fatalf("invalid server URL: %v", err)
	}
	kp := *keyPath
	if kp == "" {
		home, _ := os.UserHomeDir()
		kp = filepath.Join(home, ".cloudlatch", "id_ed25519")
	}
	priv, err := loadOrCreateKey(kp)
	if err != nil {
		log.Fatalf("load/create key: %v", err)
	}
	pub := priv.Public().(ed25519.PublicKey)
	fp := proto.KeyFingerprint(pub)

	host := strings.TrimSpace(*hostname)
	if host == "" {
		host, _ = os.Hostname()
	}

	ln, err := net.Listen("tcp", *listenAddr)
	if err != nil {
		log.Fatalf("listen %s failed: %v", *listenAddr, err)
	}
	defer ln.Close()

	fmt.Printf("CloudLatch ADB Bridge v%s\n", cliVersion)
	fmt.Printf("  本地监听: %s (静默待机，0 流量)\n", *listenAddr)
	fmt.Printf("  目标设备: %s @ %s\n", *deviceID, *serverURL)
	fmt.Printf("  本机指纹: %s\n", fp)
	fmt.Printf("  使用命令: adb connect %s\n", *listenAddr)
	fmt.Println("----------------------------------------")

	for {
		conn, err := ln.Accept()
		if err != nil {
			if err == io.EOF {
				return
			}
			continue
		}
		go handleLocalConn(conn, wsURL, *deviceID, host, priv)
	}
}
