package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
	"github.com/hashicorp/yamux"
	"github.com/lhc44/CloudLatch/internal/proto"
)

const agentVersion = "1.0.0"

func getprop(key string) string {
	out, err := exec.Command("getprop", key).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func buildWSURL(raw string) (string, error) {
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
		u.Path = "/ws/agent"
	}
	return u.String(), nil
}

var defaultFallbackDNS = []string{"223.5.5.5:53", "119.29.29.29:53", "1.1.1.1:53", "8.8.8.8:53"}

func buildNetDialer(dnsServers []string) *net.Dialer {
	d := &net.Dialer{Timeout: 12 * time.Second, KeepAlive: 30 * time.Second}
	if _, err := os.Stat("/etc/resolv.conf"); err == nil {
		return d
	}
	if len(dnsServers) == 0 {
		dnsServers = defaultFallbackDNS
	}
	var next atomic.Uint64
	d.Resolver = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			if network == "" {
				network = "udp"
			}
			var lastErr error
			base := &net.Dialer{Timeout: 4 * time.Second}
			n := len(dnsServers)
			start := int((next.Add(1) - 1) % uint64(n))
			for i := 0; i < n; i++ {
				srv := dnsServers[(start+i)%n]
				conn, err := base.DialContext(ctx, network, srv)
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			return nil, lastErr
		},
	}
	return d
}

func loadTLSConfig() *tls.Config {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	// Android system CA directories (Android <=13 & Android 14+ Conscrypt APEX)
	for _, dir := range []string{"/system/etc/security/cacerts", "/apex/com.android.conscrypt/cacerts"} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			if pemData, err := os.ReadFile(filepath.Join(dir, e.Name())); err == nil {
				pool.AppendCertsFromPEM(pemData)
			}
		}
	}
	return &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
}

func lanConfigPath() string {
	if exe, err := os.Executable(); err == nil && exe != "" {
		return filepath.Join(filepath.Dir(exe), "lan_server.conf")
	}
	return "/data/local/cloudlatch/lan_server.conf"
}

func loadLANServer(flagVal string) string {
	if v := strings.TrimRight(strings.TrimSpace(flagVal), "/"); v != "" {
		return v
	}
	if raw, err := os.ReadFile(lanConfigPath()); err == nil {
		return strings.TrimRight(strings.TrimSpace(string(raw)), "/")
	}
	return ""
}

func saveLANServer(v string) {
	v = strings.TrimRight(strings.TrimSpace(v), "/")
	p := lanConfigPath()
	if v == "" {
		_ = os.Remove(p)
		return
	}
	_ = os.WriteFile(p, []byte(v+"\n"), 0o600)
}

func probeLAN(lanBase string, netDialer *net.Dialer, tlsCfg *tls.Config) bool {
	lanBase = strings.TrimRight(strings.TrimSpace(lanBase), "/")
	if lanBase == "" {
		return false
	}
	if !strings.Contains(lanBase, "://") {
		lanBase = "http://" + lanBase
	}
	client := &http.Client{
		Timeout: 1500 * time.Millisecond,
		Transport: &http.Transport{
			DialContext:       netDialer.DialContext,
			TLSClientConfig:   tlsCfg,
			DisableKeepAlives: true,
		},
	}
	resp, err := client.Get(lanBase + "/ping")
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func runOnce(wsURL, deviceID, token, targetAddr, model, androidVer string, isLAN bool, netDialer *net.Dialer, tlsCfg *tls.Config, onControl func(proto.AgentControl) bool) (bool, error) {
	handshakeTimeout := 15 * time.Second
	if isLAN {
		handshakeTimeout = 3 * time.Second
	}
	dialer := websocket.Dialer{
		HandshakeTimeout: handshakeTimeout,
		NetDialContext:   netDialer.DialContext,
		TLSClientConfig:  tlsCfg,
	}
	hdr := http.Header{
		"User-Agent": []string{"CloudLatch-Agent/" + agentVersion},
	}
	if isLAN {
		hdr.Set("X-CloudLatch-Route", "lan")
	}
	ws, _, err := dialer.Dial(wsURL, hdr)
	if err != nil {
		return false, fmt.Errorf("dial %s: %w", wsURL, err)
	}
	defer ws.Close()

	hello := proto.AgentHello{
		DeviceID:       deviceID,
		Token:          token,
		TargetAddr:     targetAddr,
		Model:          model,
		AndroidVersion: androidVer,
		AgentVersion:   agentVersion,
	}
	if err := ws.WriteJSON(hello); err != nil {
		return false, fmt.Errorf("send hello: %w", err)
	}

	_ = ws.SetReadDeadline(time.Now().Add(15 * time.Second))
	_, rawAck, err := ws.ReadMessage()
	if err != nil {
		return false, fmt.Errorf("read ack: %w", err)
	}
	var ack proto.AgentAck
	if err := json.Unmarshal(rawAck, &ack); err != nil || !ack.OK {
		return false, fmt.Errorf("auth rejected: %s", ack.Error)
	}

	readTimeout := 75 * time.Second
	if isLAN {
		readTimeout = 25 * time.Second
	}
	_ = ws.SetReadDeadline(time.Now().Add(readTimeout))
	ws.SetPingHandler(func(appData string) error {
		_ = ws.SetReadDeadline(time.Now().Add(readTimeout))
		return ws.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(5*time.Second))
	})

	wsConn := proto.NewWSConn(ws)
	var switchMu sync.Mutex
	switched := false
	wsConn.SetTextHandler(func(raw []byte) {
		var ctrl proto.AgentControl
		if err := json.Unmarshal(raw, &ctrl); err != nil {
			return
		}
		if onControl != nil && onControl(ctrl) {
			switchMu.Lock()
			switched = true
			switchMu.Unlock()
			_ = ws.Close()
		}
	})

	cfg := yamux.DefaultConfig()
	cfg.EnableKeepAlive = false
	cfg.LogOutput = io.Discard

	mux, err := yamux.Server(wsConn, cfg)
	if err != nil {
		return false, fmt.Errorf("yamux server init: %w", err)
	}
	defer mux.Close()

	routeLabel := "cloudflare"
	if isLAN {
		routeLabel = "lan"
	}
	log.Printf("[agent] online (%s standby) -> %s (target=%s)", routeLabel, wsURL, targetAddr)

	for {
		stream, err := mux.Accept()
		if err != nil {
			switchMu.Lock()
			wasSwitched := switched
			switchMu.Unlock()
			return wasSwitched, fmt.Errorf("tunnel closed: %w", err)
		}
		go handleStream(stream, targetAddr)
	}
}

func handleStream(stream net.Conn, targetAddr string) {
	defer stream.Close()
	local, err := net.DialTimeout("tcp", targetAddr, 4*time.Second)
	if err != nil {
		log.Printf("[agent] dial local adbd %s failed: %v", targetAddr, err)
		return
	}
	defer local.Close()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(local, stream)
		_ = local.Close()
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(stream, local)
		_ = stream.Close()
	}()
	wg.Wait()
}

func main() {
	serverURL := flag.String("server", "", "CloudLatch server URL (e.g. https://phone.spacesi.dpdns.org)")
	lanServerFlag := flag.String("lan-server", "", "Optional LAN server URL (e.g. http://192.168.31.157:8792)")
	deviceID := flag.String("device", "", "Device ID registered in CloudLatch")
	token := flag.String("token", "", "Device token from CloudLatch console")
	target := flag.String("target", "127.0.0.1:5555", "Local ADB daemon address on phone")
	dnsFlag := flag.String("dns", strings.Join(defaultFallbackDNS, ","), "Fallback DNS servers when /etc/resolv.conf is absent (Android)")
	flag.Parse()

	if *serverURL == "" || *deviceID == "" || *token == "" {
		log.Fatal("usage: cloudlatch-agent -server https://your-domain -device <id> -token <token> [-lan-server http://192.168.x.x:8792] [-target 127.0.0.1:5555]")
	}
	wanWSURL, err := buildWSURL(*serverURL)
	if err != nil {
		log.Fatalf("invalid server url: %v", err)
	}

	var dnsServers []string
	for _, s := range strings.Split(*dnsFlag, ",") {
		s = strings.TrimSpace(s)
		if s != "" {
			if !strings.Contains(s, ":") {
				s += ":53"
			}
			dnsServers = append(dnsServers, s)
		}
	}
	netDialer := buildNetDialer(dnsServers)
	tlsCfg := loadTLSConfig()

	var lanMu sync.RWMutex
	lanBase := loadLANServer(*lanServerFlag)
	if lanBase != "" {
		log.Printf("[agent] loaded LAN server: %s", lanBase)
	}

	model := getprop("ro.product.model")
	androidVer := getprop("ro.build.version.release")

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)

	backoff := 2 * time.Second
	for {
		start := time.Now()
		lanMu.RLock()
		curLAN := lanBase
		lanMu.RUnlock()

		dialURL := wanWSURL
		isLAN := false
		if curLAN != "" && probeLAN(curLAN, netDialer, tlsCfg) {
			if u, uerr := buildWSURL(curLAN); uerr == nil {
				dialURL = u
				isLAN = true
			}
		}

		switched, err := runOnce(dialURL, *deviceID, *token, *target, model, androidVer, isLAN, netDialer, tlsCfg, func(ctrl proto.AgentControl) bool {
			if ctrl.Cmd != "try_lan" {
				return false
			}
			newLAN := strings.TrimRight(strings.TrimSpace(ctrl.LANServer), "/")
			lanMu.Lock()
			lanBase = newLAN
			lanMu.Unlock()
			saveLANServer(newLAN)

			if newLAN == "" {
				if isLAN {
					log.Printf("[agent] LAN cleared via web control, switching back to Cloudflare")
					return true
				}
				return false
			}
			if isLAN {
				log.Printf("[agent] already on LAN (%s)", newLAN)
				return false
			}
			if probeLAN(newLAN, netDialer, tlsCfg) {
				log.Printf("[agent] LAN %s reachable! Switching from Cloudflare -> LAN", newLAN)
				return true
			}
			log.Printf("[agent] LAN %s unreachable, staying on Cloudflare", newLAN)
			return false
		})
		if switched {
			backoff = 2 * time.Second
			continue
		}
		log.Printf("[agent] disconnected: %v", err)
		if time.Since(start) > 30*time.Second || isLAN {
			backoff = 2 * time.Second
		}
		select {
		case <-stop:
			log.Println("[agent] exiting")
			return
		case <-time.After(backoff):
			backoff *= 2
			if backoff > 30*time.Second {
				backoff = 30 * time.Second
			}
		}
	}
}
