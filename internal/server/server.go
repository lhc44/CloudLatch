package server

import (
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/lhc44/CloudLatch/internal/adb"
	"github.com/lhc44/CloudLatch/internal/auth"
	"github.com/lhc44/CloudLatch/internal/fmp4"
	"github.com/lhc44/CloudLatch/internal/mcp"
	"github.com/lhc44/CloudLatch/internal/proto"
	"github.com/lhc44/CloudLatch/internal/scrcpy"
	"github.com/lhc44/CloudLatch/internal/store"
	"github.com/lhc44/CloudLatch/internal/tunnel"
)

//go:embed web/index.html
var webFS embed.FS

var upgrader = websocket.Upgrader{
	ReadBufferSize:  32 * 1024,
	WriteBufferSize: 32 * 1024,
	CheckOrigin:     func(r *http.Request) bool { return true },
}

type MediaLease struct {
	ID            string
	DeviceID      string
	Kind          string // "screen", "camera", "mic"
	Session       *scrcpy.Session
	StartedAt     time.Time
	LastHeartbeat time.Time
	Visible       bool
	HiddenSince   time.Time
	AllowBg       bool
	Cancel        context.CancelFunc
	mu            sync.Mutex
}

type Server struct {
	Store       *store.Store
	Auth        *auth.Manager
	Hub         *tunnel.Hub
	ADB         *adb.Manager
	MCP         *mcp.Server
	DataDir     string
	ScrcpyJar   string

	leaseMu sync.Mutex
	leases  map[string]*MediaLease // leaseID -> lease

	sseMu   sync.Mutex
	sseSubs map[chan string]struct{}
}

func New(st *store.Store, authMode, dataDir, adbBin string, adbPort int, scrcpyJar string) *Server {
	s := &Server{
		Store:     st,
		DataDir:   dataDir,
		ScrcpyJar: scrcpyJar,
		leases:    map[string]*MediaLease{},
		sseSubs:   map[chan string]struct{}{},
	}
	s.Auth = &auth.Manager{
		Mode:   authMode,
		Secret: func() string { return st.Settings().CookieSecret },
	}
	s.Hub = tunnel.NewHub(func() {
		s.broadcast("state", map[string]any{"ts": time.Now().Unix()})
	})
	s.ADB = adb.NewManager(adbBin, adbPort, dataDir, scrcpyJar, st, s.Hub, func(kind string, payload any) {
		s.broadcast(kind, payload)
	})
	s.MCP = mcp.New(st, s.Hub, s.ADB)
	go s.leaseWatchdog()
	return s
}

func (s *Server) broadcast(event string, payload any) {
	b, _ := json.Marshal(map[string]any{"event": event, "data": payload, "ts": time.Now().Unix()})
	msg := string(b)
	s.sseMu.Lock()
	for ch := range s.sseSubs {
		select {
		case ch <- msg:
		default:
		}
	}
	s.sseMu.Unlock()
}

// leaseWatchdog enforces Page Visibility 15s background cutoff, 20s heartbeat loss, and foreground cap.
func (s *Server) leaseWatchdog() {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		cfg := s.Store.Settings()
		bgCutoff := time.Duration(cfg.WebBgCutoffSec) * time.Second
		if bgCutoff < 5*time.Second {
			bgCutoff = 15 * time.Second
		}
		fgCap := time.Duration(cfg.WebFgCapMin) * time.Minute
		now := time.Now()

		var expired []*MediaLease
		s.leaseMu.Lock()
		for id, l := range s.leases {
			l.mu.Lock()
			drop := false
			reason := ""
			if now.Sub(l.LastHeartbeat) > 22*time.Second {
				drop = true
				reason = "heartbeat_lost"
			} else if !l.Visible && !l.AllowBg && !l.HiddenSince.IsZero() && now.Sub(l.HiddenSince) >= bgCutoff {
				drop = true
				reason = "tab_hidden_cutoff"
			} else if fgCap > 0 && now.Sub(l.StartedAt) >= fgCap {
				drop = true
				reason = "foreground_cap"
			}
			l.mu.Unlock()
			if drop {
				log.Printf("[lease] closing %s (%s/%s) reason=%s", id, l.DeviceID, l.Kind, reason)
				delete(s.leases, id)
				expired = append(expired, l)
			}
		}
		s.leaseMu.Unlock()

		for _, l := range expired {
			l.Cancel()
			if l.Session != nil {
				l.Session.Close()
			}
			s.broadcast("lease_stopped", map[string]any{"lease_id": l.ID, "device_id": l.DeviceID, "kind": l.Kind})
		}
	}
}

func (s *Server) stopDeviceLeases(deviceID, kind string) {
	var stopped []*MediaLease
	s.leaseMu.Lock()
	for id, l := range s.leases {
		if l.DeviceID == deviceID && (kind == "" || l.Kind == kind) {
			delete(s.leases, id)
			stopped = append(stopped, l)
		}
	}
	s.leaseMu.Unlock()
	for _, l := range stopped {
		l.Cancel()
		if l.Session != nil {
			l.Session.Close()
		}
	}
}

func (s *Server) activeScreenLease(deviceID string) *MediaLease {
	s.leaseMu.Lock()
	defer s.leaseMu.Unlock()
	for _, l := range s.leases {
		if l.DeviceID == deviceID && l.Kind == "screen" {
			return l
		}
	}
	return nil
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// Lightweight health/LAN probe endpoint (no auth required)
	mux.HandleFunc("/ping", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	// WebSocket endpoints (bypass browser SSO cookie; use own token / Ed25519 auth)
	mux.HandleFunc("/ws/agent", s.handleAgentWS)
	mux.HandleFunc("/ws/adb", s.handleADBWS)

	// Auth endpoints
	mux.HandleFunc("/api/me", s.handleMe)
	mux.HandleFunc("/api/login", s.handleLogin)
	mux.HandleFunc("/api/logout", s.handleLogout)

	// Remote MCP Streamable HTTP endpoint (bypass browser SSO cookie; uses MCP enable switch + Bearer/Path token)
	mux.Handle("/mcp", s.MCP)
	mux.Handle("/mcp/", s.MCP)

	// Protected API & Stream endpoints
	mux.HandleFunc("/api/state", s.requireAuth(s.handleState))
	mux.HandleFunc("/api/events", s.requireAuth(s.handleSSE))
	mux.HandleFunc("/api/devices", s.requireAuth(s.handleDevices))
	mux.HandleFunc("/api/devices/", s.requireAuth(s.handleDeviceAction))
	mux.HandleFunc("/api/visitors/", s.requireAuth(s.handleVisitorAction))
	mux.HandleFunc("/api/settings", s.requireAuth(s.handleSettings))
	mux.HandleFunc("/api/mcp/keys", s.requireAuth(s.handleMCPKeys))
	mux.HandleFunc("/api/mcp/keys/", s.requireAuth(s.handleMCPKeyAction))
	mux.HandleFunc("/api/mcp/clear-logs", s.requireAuth(s.handleMCPClearLogs))
	mux.HandleFunc("/api/lease/heartbeat", s.requireAuth(s.handleLeaseHeartbeat))
	mux.HandleFunc("/api/lease/stop", s.requireAuth(s.handleLeaseStop))
	mux.HandleFunc("/stream/", s.requireAuth(s.handleStream))
	mux.HandleFunc("/downloads/", func(w http.ResponseWriter, r *http.Request) {
		name := filepath.Base(strings.TrimPrefix(r.URL.Path, "/downloads/"))
		if strings.HasPrefix(name, "cloudlatch-cli-") {
			s.handleDownloads(w, r)
			return
		}
		s.requireAuth(s.handleDownloads)(w, r)
	})

	// Embedded Liquid Glass UI
	mux.HandleFunc("/", s.handleIndex)
	return mux
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.Auth.IsAuthenticated(r); !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "请先登录"})
			return
		}
		next(w, r)
	}
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	data, err := webFS.ReadFile("web/index.html")
	if err != nil {
		http.Error(w, "UI missing", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(data)
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	user, ok := s.Auth.IsAuthenticated(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": ok,
		"user":          user,
		"auth_mode":     s.Auth.Mode,
		"needs_setup":   s.Auth.Mode == "standalone" && s.Store.Settings().AdminPassHash == "",
	})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Password) < 6 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "密码至少 6 位"})
		return
	}
	cfg := s.Store.Settings()
	if cfg.AdminPassHash == "" {
		// First-run setup
		hash := auth.HashPassword(req.Password)
		_ = s.Store.UpdateSettings(func(st *store.Settings) { st.AdminPassHash = hash })
		s.Auth.SetSessionCookie(w, r, "admin")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "user": "admin"})
		return
	}
	if !auth.VerifyPassword(req.Password, cfg.AdminPassHash) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "密码错误"})
		return
	}
	s.Auth.SetSessionCookie(w, r, "admin")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "user": "admin"})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	s.Auth.ClearSessionCookie(w)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	devs := s.Store.ListDevices()
	type devView struct {
		store.Device
		Online         bool     `json:"online"`
		Route          string   `json:"route,omitempty"`
		ConnectedAt    int64    `json:"connected_at,omitempty"`
		ActiveStreams  int64    `json:"active_streams"`
		ActiveMedia    []string `json:"active_media"`
	}
	s.leaseMu.Lock()
	mediaByDev := map[string][]string{}
	for _, l := range s.leases {
		mediaByDev[l.DeviceID] = append(mediaByDev[l.DeviceID], l.Kind)
	}
	s.leaseMu.Unlock()

	views := make([]devView, 0, len(devs))
	for _, d := range devs {
		info := s.Hub.Status(d.ID)
		v := devView{
			Device:        d,
			Online:        info.Online,
			Route:         info.Route,
			ConnectedAt:   info.ConnectedAt,
			ActiveStreams: info.ActiveStreams,
			ActiveMedia:   mediaByDev[d.ID],
		}
		if v.ActiveMedia == nil {
			v.ActiveMedia = []string{}
		}
		if info.Model != "" {
			v.Model = info.Model
		}
		if info.AndroidVersion != "" {
			v.AndroidVersion = info.AndroidVersion
		}
		views = append(views, v)
	}

	cfg := s.Store.Settings()
	pubURL := cfg.PublicURL
	if pubURL == "" {
		scheme := "http"
		if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
			scheme = "https"
		}
		pubURL = scheme + "://" + r.Host
	}

	downloads := []string{}
	if entries, err := os.ReadDir(filepath.Join(s.DataDir, "downloads")); err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				downloads = append(downloads, e.Name())
			}
		}
	}

	visitors := s.Store.ListVisitors()
	aliasByKey := make(map[string]string, len(visitors))
	for _, v := range visitors {
		if v.Alias != "" {
			aliasByKey[v.DeviceID+":"+v.Fingerprint] = v.Alias
		}
	}
	activeSessions := s.ADB.ListActiveSessions()
	for i := range activeSessions {
		if al, ok := aliasByKey[activeSessions[i].DeviceID+":"+activeSessions[i].Fingerprint]; ok {
			activeSessions[i].Alias = al
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"devices":             views,
		"visitors":            visitors,
		"active_adb_sessions": activeSessions,
		"mcp_keys":            s.Store.ListMCPKeys(),
		"mcp_logs":            s.MCP.ListLogs(),
		"warm_shells":         s.ADB.ListWarmShells(),
		"settings": map[string]any{
			"adb_idle_timeout_sec": cfg.ADBIdleTimeoutSec,
			"web_bg_cutoff_sec":    cfg.WebBgCutoffSec,
			"web_fg_cap_min":       cfg.WebFgCapMin,
			"public_url":           pubURL,
			"lan_server":           cfg.LANServer,
			"mcp_enabled":          cfg.MCPEnabled,
		},
		"capabilities": map[string]any{
			"adb_ready":        s.ADB.ADBAvailable(),
			"scrcpy_ready":     scrcpy.VerifyServerJar(s.ScrcpyJar),
			"auth_mode":        s.Auth.Mode,
			"active_adb_count": len(activeSessions),
		},
		"downloads": downloads,
	})
}

func (s *Server) handleSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")

	ch := make(chan string, 16)
	s.sseMu.Lock()
	s.sseSubs[ch] = struct{}{}
	s.sseMu.Unlock()
	defer func() {
		s.sseMu.Lock()
		delete(s.sseSubs, ch)
		s.sseMu.Unlock()
	}()

	_, _ = fmt.Fprintf(w, "data: {\"event\":\"connected\"}\n\n")
	flusher.Flush()

	keepalive := time.NewTicker(25 * time.Second)
	defer keepalive.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case msg := <-ch:
			_, _ = fmt.Fprintf(w, "data: %s\n\n", msg)
			flusher.Flush()
		case <-keepalive.C:
			_, _ = fmt.Fprintf(w, ": ping\n\n")
			flusher.Flush()
		}
	}
}

func (s *Server) handleDevices(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式错误"})
		return
	}
	dev, err := s.Store.CreateDevice(req.ID, req.Name)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	s.broadcast("state", nil)
	writeJSON(w, http.StatusCreated, dev)
}

func (s *Server) handleDeviceAction(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/devices/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		http.NotFound(w, r)
		return
	}
	id := parts[0]
	action := ""
	if len(parts) > 1 {
		action = parts[1]
	}

	if r.Method == http.MethodDelete && action == "" {
		s.stopDeviceLeases(id, "")
		s.ADB.KickDeviceADB(id)
		s.Hub.Disconnect(id)
		if err := s.Store.DeleteDevice(id); err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "设备不存在"})
			return
		}
		s.broadcast("state", nil)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}

	switch action {
	case "pause":
		var req struct {
			Paused bool `json:"paused"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		dev, err := s.Store.UpdateDevice(id, func(d *store.Device) { d.Paused = req.Paused })
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "设备不存在"})
			return
		}
		if req.Paused {
			s.stopDeviceLeases(id, "")
			s.ADB.KickDeviceADB(id)
		}
		s.broadcast("state", nil)
		writeJSON(w, http.StatusOK, dev)

	case "try-lan":
		var req struct {
			LANServer string `json:"lan_server"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		lan := strings.TrimRight(strings.TrimSpace(req.LANServer), "/")
		if lan == "" {
			lan = strings.TrimRight(strings.TrimSpace(s.Store.Settings().LANServer), "/")
		}
		if err := s.Hub.SendControl(id, proto.AgentControl{Cmd: "try_lan", LANServer: lan}); err != nil {
			if errors.Is(err, tunnel.ErrDeviceOffline) {
				writeJSON(w, http.StatusConflict, map[string]string{"error": "设备当前离线，无法下发探测指令"})
				return
			}
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		msg := "已下发内网探测指令：若内网可达将自动秒切，否则保持当前外网连接"
		if lan == "" {
			msg = "已清空内网地址并通知设备切回外网"
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg})

	case "reauth":
		s.stopDeviceLeases(id, "")
		authorized, msg, err := s.ADB.ReauthDevice(id)
		if err != nil {
			if errors.Is(err, tunnel.ErrDeviceOffline) {
				writeJSON(w, http.StatusConflict, map[string]string{"error": "设备当前离线，请先在手机端启动 cloudlatch-agent"})
				return
			}
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		s.broadcast("state", nil)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":         true,
			"authorized": authorized,
			"message":    msg,
		})

	case "adb-toggle":
		var req struct {
			Enabled bool `json:"enabled"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		dev, err := s.Store.UpdateDevice(id, func(d *store.Device) { d.ADBEnabled = req.Enabled })
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "设备不存在"})
			return
		}
		if !req.Enabled {
			s.ADB.KickDeviceADB(id)
		}
		s.broadcast("state", nil)
		writeJSON(w, http.StatusOK, dev)

	case "phone-status":
		st, err := s.ADB.QueryPhoneStatus(id)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, st)

	case "key":
		var req struct {
			Key string `json:"key"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "无效按键"})
			return
		}
		if err := s.ADB.SendKey(id, req.Key); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})

	case "touch":
		lease := s.activeScreenLease(id)
		if lease == nil || lease.Session == nil {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "实时投屏未启动"})
			return
		}
		var req struct {
			Op       string `json:"op"` // tap, swipe, clipboard-read, clipboard-write
			X        uint32 `json:"x"`
			Y        uint32 `json:"y"`
			X2       uint32 `json:"x2"`
			Y2       uint32 `json:"y2"`
			Width    uint32 `json:"width"`
			Height   uint32 `json:"height"`
			Duration uint32 `json:"duration"`
			Text     string `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "无效操控参数"})
			return
		}
		lease.mu.Lock()
		lease.LastHeartbeat = time.Now()
		lease.mu.Unlock()

		switch req.Op {
		case "tap":
			if err := lease.Session.Tap(req.X, req.Y, req.Width, req.Height); err != nil {
				writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		case "swipe":
			if err := lease.Session.Swipe(req.X, req.Y, req.X2, req.Y2, req.Width, req.Height, req.Duration); err != nil {
				writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		case "clipboard-read":
			txt, err := lease.Session.ReadClipboard()
			if err != nil {
				writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"text": txt})
		case "clipboard-write":
			if err := lease.Session.WriteClipboard(req.Text); err != nil {
				writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "未知操作"})
		}

	default:
		http.NotFound(w, r)
	}
}

func (s *Server) handleVisitorAction(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/visitors/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		http.NotFound(w, r)
		return
	}
	id := parts[0]
	action := ""
	if len(parts) > 1 {
		action = parts[1]
	}

	if r.Method == http.MethodDelete && action == "" {
		_ = s.Store.DeleteVisitor(id)
		s.broadcast("state", nil)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}

	switch action {
	case "approve":
		var req struct {
			Mode string `json:"mode"` // permanent or once
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Mode != "once" {
			req.Mode = "permanent"
		}
		vis, err := s.Store.SetVisitorStatus(id, "approved", req.Mode)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "访客记录不存在"})
			return
		}
		s.broadcast("state", nil)
		writeJSON(w, http.StatusOK, vis)
	case "alias":
		var req struct {
			Alias string `json:"alias"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "参数错误"})
			return
		}
		vis, err := s.Store.SetVisitorAlias(id, req.Alias)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "访客记录不存在"})
			return
		}
		s.broadcast("state", nil)
		writeJSON(w, http.StatusOK, vis)
	case "revoke":
		vis, err := s.Store.SetVisitorStatus(id, "revoked", "")
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "访客记录不存在"})
			return
		}
		s.ADB.KickVisitor(vis.Fingerprint)
		s.broadcast("state", nil)
		writeJSON(w, http.StatusOK, vis)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req struct {
		ADBIdleTimeoutSec *int    `json:"adb_idle_timeout_sec"`
		WebBgCutoffSec    *int    `json:"web_bg_cutoff_sec"`
		WebFgCapMin       *int    `json:"web_fg_cap_min"`
		PublicURL         *string `json:"public_url"`
		LANServer         *string `json:"lan_server"`
		MCPEnabled        *bool   `json:"mcp_enabled"`
		MCPAllowShell     *bool   `json:"mcp_allow_shell"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "参数错误"})
		return
	}
	_ = s.Store.UpdateSettings(func(st *store.Settings) {
		if req.ADBIdleTimeoutSec != nil && *req.ADBIdleTimeoutSec >= 15 && *req.ADBIdleTimeoutSec <= 3600 {
			st.ADBIdleTimeoutSec = *req.ADBIdleTimeoutSec
		}
		if req.WebBgCutoffSec != nil && *req.WebBgCutoffSec >= 5 && *req.WebBgCutoffSec <= 300 {
			st.WebBgCutoffSec = *req.WebBgCutoffSec
		}
		if req.WebFgCapMin != nil && *req.WebFgCapMin >= 0 && *req.WebFgCapMin <= 480 {
			st.WebFgCapMin = *req.WebFgCapMin
		}
		if req.PublicURL != nil {
			st.PublicURL = strings.TrimRight(strings.TrimSpace(*req.PublicURL), "/")
		}
		if req.LANServer != nil {
			st.LANServer = strings.TrimRight(strings.TrimSpace(*req.LANServer), "/")
		}
		if req.MCPEnabled != nil {
			st.MCPEnabled = *req.MCPEnabled
			if st.MCPEnabled && st.MCPToken == "" {
				st.MCPToken = store.RandomHex(16)
			}
		}
		if req.MCPAllowShell != nil {
			st.MCPAllowShell = *req.MCPAllowShell
		}
	})
	s.broadcast("state", nil)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleMCPKeys(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, s.Store.ListMCPKeys())
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req struct {
		Name           string   `json:"name"`
		AllowShell     bool     `json:"allow_shell"`
		AllowedDevices []string `json:"allowed_devices"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	k, err := s.Store.CreateMCPKey(req.Name, req.AllowShell, req.AllowedDevices)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.broadcast("state", nil)
	writeJSON(w, http.StatusCreated, k)
}

func (s *Server) handleMCPKeyAction(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/mcp/keys/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		http.NotFound(w, r)
		return
	}
	id := parts[0]
	action := ""
	if len(parts) > 1 {
		action = parts[1]
	}

	if r.Method == http.MethodDelete && action == "" {
		if err := s.Store.DeleteMCPKey(id); err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "MCP 密钥不存在"})
			return
		}
		s.broadcast("state", nil)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}

	switch action {
	case "toggle":
		var req struct {
			Disabled *bool `json:"disabled"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		k, err := s.Store.UpdateMCPKey(id, func(mk *store.MCPKey) {
			if req.Disabled != nil {
				mk.Disabled = *req.Disabled
			} else {
				mk.Disabled = !mk.Disabled
			}
		})
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "MCP 密钥不存在"})
			return
		}
		s.broadcast("state", nil)
		writeJSON(w, http.StatusOK, k)

	case "shell":
		var req struct {
			AllowShell *bool `json:"allow_shell"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		k, err := s.Store.UpdateMCPKey(id, func(mk *store.MCPKey) {
			if req.AllowShell != nil {
				mk.AllowShell = *req.AllowShell
			} else {
				mk.AllowShell = !mk.AllowShell
			}
		})
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "MCP 密钥不存在"})
			return
		}
		s.broadcast("state", nil)
		writeJSON(w, http.StatusOK, k)

	case "devices":
		var req struct {
			AllowedDevices []string `json:"allowed_devices"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		clean := store.CleanDeviceList(req.AllowedDevices)
		k, err := s.Store.UpdateMCPKey(id, func(mk *store.MCPKey) { mk.AllowedDevices = clean })
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "MCP 密钥不存在"})
			return
		}
		s.broadcast("state", nil)
		writeJSON(w, http.StatusOK, k)

	case "rename":
		var req struct {
			Name string `json:"name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		name := strings.TrimSpace(req.Name)
		if name == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "名称不能为空"})
			return
		}
		if len([]rune(name)) > 48 {
			name = string([]rune(name)[:48])
		}
		k, err := s.Store.UpdateMCPKey(id, func(mk *store.MCPKey) { mk.Name = name })
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "MCP 密钥不存在"})
			return
		}
		s.broadcast("state", nil)
		writeJSON(w, http.StatusOK, k)

	default:
		http.NotFound(w, r)
	}
}

func (s *Server) handleMCPClearLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	s.MCP.ClearLogs()
	s.broadcast("state", nil)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleLeaseHeartbeat(w http.ResponseWriter, r *http.Request) {
	var req struct {
		LeaseID string `json:"lease_id"`
		Visible bool   `json:"visible"`
		AllowBg bool   `json:"allow_bg"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.LeaseID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "missing lease_id"})
		return
	}
	s.leaseMu.Lock()
	l, ok := s.leases[req.LeaseID]
	s.leaseMu.Unlock()
	if !ok {
		writeJSON(w, http.StatusGone, map[string]string{"error": "lease_expired"})
		return
	}
	now := time.Now()
	l.mu.Lock()
	l.LastHeartbeat = now
	l.AllowBg = req.AllowBg && l.Kind == "mic"
	if req.Visible {
		l.Visible = true
		l.HiddenSince = time.Time{}
	} else {
		if l.Visible || l.HiddenSince.IsZero() {
			l.HiddenSince = now
		}
		l.Visible = false
	}
	l.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleLeaseStop(w http.ResponseWriter, r *http.Request) {
	var req struct {
		LeaseID  string `json:"lease_id"`
		DeviceID string `json:"device_id"`
		Kind     string `json:"kind"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	if req.LeaseID != "" {
		s.leaseMu.Lock()
		l, ok := s.leases[req.LeaseID]
		if ok {
			delete(s.leases, req.LeaseID)
		}
		s.leaseMu.Unlock()
		if ok {
			l.Cancel()
			if l.Session != nil {
				l.Session.Close()
			}
		}
	} else if req.DeviceID != "" {
		s.stopDeviceLeases(req.DeviceID, req.Kind)
	}
	s.broadcast("state", nil)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	// Path: /stream/{device_id}/{screen|camera|mic}
	rest := strings.TrimPrefix(r.URL.Path, "/stream/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) != 2 {
		http.NotFound(w, r)
		return
	}
	deviceID, kind := parts[0], parts[1]
	if kind != "screen" && kind != "camera" && kind != "mic" {
		http.NotFound(w, r)
		return
	}
	if !scrcpy.VerifyServerJar(s.ScrcpyJar) {
		http.Error(w, "scrcpy-server-v4.0 未就绪", http.StatusServiceUnavailable)
		return
	}
	serial, err := s.ADB.EnsureConnected(deviceID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}

	// Replace any existing lease of the same kind for this device
	s.stopDeviceLeases(deviceID, kind)

	leaseID := r.URL.Query().Get("lease_id")
	if leaseID == "" {
		leaseID = store.RandomHex(8)
	}
	allowBg := kind == "mic" && r.URL.Query().Get("allow_bg") == "1"

	profName := r.URL.Query().Get("profile")
	if profName == "" {
		if kind == "camera" {
			profName = "low"
		} else {
			profName = "balanced"
		}
	}
	customKbps, _ := strconv.Atoi(r.URL.Query().Get("kbps"))
	prof, err := scrcpy.SelectVideoProfile(profName, customKbps)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	sess := scrcpy.NewSession(s.ADB.BaseArgs(serial), s.ADB.Env(), s.ScrcpyJar)
	switch kind {
	case "screen":
		err = sess.StartScreen(prof)
	case "camera":
		facing := r.URL.Query().Get("facing")
		err = sess.StartCamera(facing, prof)
		if err != nil {
			// Wake up once and retry for deep-sleep Android 12+ devices
			_ = s.ADB.SendKey(deviceID, "wake")
			time.Sleep(600 * time.Millisecond)
			sess.Close()
			sess = scrcpy.NewSession(s.ADB.BaseArgs(serial), s.ADB.Env(), s.ScrcpyJar)
			err = sess.StartCamera(facing, prof)
		}
	case "mic":
		err = sess.StartMic()
	}
	if err != nil {
		sess.Close()
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if r.Context().Err() != nil {
		sess.Close()
		return
	}

	ctx, cancel := context.WithCancel(r.Context())
	now := time.Now()
	lease := &MediaLease{
		ID:            leaseID,
		DeviceID:      deviceID,
		Kind:          kind,
		Session:       sess,
		StartedAt:     now,
		LastHeartbeat: now,
		Visible:       true,
		AllowBg:       allowBg,
		Cancel:        cancel,
	}
	s.leaseMu.Lock()
	s.leases[leaseID] = lease
	s.leaseMu.Unlock()
	s.broadcast("state", nil)

	defer func() {
		s.leaseMu.Lock()
		if s.leases[leaseID] == lease {
			delete(s.leases, leaseID)
		}
		s.leaseMu.Unlock()
		cancel()
		sess.Close()
		s.broadcast("state", nil)
	}()

	flusher, _ := w.(http.Flusher)
	if kind == "mic" {
		w.Header().Set("Content-Type", "audio/mp4")
	} else {
		w.Header().Set("Content-Type", "video/mp4")
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("X-CloudLatch-Lease", leaseID)

	allowed := func() bool {
		select {
		case <-ctx.Done():
			return false
		default:
			return true
		}
	}
	emit := func(chunk []byte) error {
		if _, err := w.Write(chunk); err != nil {
			return err
		}
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	}

	if kind == "mic" {
		_ = fmp4.StreamAudioMP4(sess.Audio, allowed, emit)
	} else {
		_ = fmp4.StreamVideoMP4(sess.Video, prof.FPS, allowed, emit)
	}
}

func (s *Server) handleDownloads(w http.ResponseWriter, r *http.Request) {
	name := filepath.Base(strings.TrimPrefix(r.URL.Path, "/downloads/"))
	if name == "" || name == "." || strings.Contains(name, "..") {
		http.NotFound(w, r)
		return
	}
	full := filepath.Join(s.DataDir, "downloads", name)
	if _, err := os.Stat(full); err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
	http.ServeFile(w, r, full)
}

func (s *Server) handleAgentWS(w http.ResponseWriter, r *http.Request) {
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	_ = ws.SetReadDeadline(time.Now().Add(15 * time.Second))
	_, raw, err := ws.ReadMessage()
	if err != nil {
		_ = ws.Close()
		return
	}
	var hello proto.AgentHello
	if err := json.Unmarshal(raw, &hello); err != nil || hello.DeviceID == "" || hello.Token == "" {
		_ = ws.WriteJSON(proto.AgentAck{OK: false, Error: "invalid agent hello"})
		_ = ws.Close()
		return
	}
	dev, ok := s.Store.GetDevice(hello.DeviceID)
	if !ok || subtle.ConstantTimeCompare([]byte(dev.Token), []byte(hello.Token)) != 1 {
		_ = ws.WriteJSON(proto.AgentAck{OK: false, Error: "invalid device credentials"})
		_ = ws.Close()
		return
	}
	_, _ = s.Store.UpdateDevice(hello.DeviceID, func(d *store.Device) {
		d.LastSeen = time.Now().Unix()
		if hello.Model != "" {
			d.Model = hello.Model
		}
		if hello.AndroidVersion != "" {
			d.AndroidVersion = hello.AndroidVersion
		}
	})
	if err := ws.WriteJSON(proto.AgentAck{OK: true}); err != nil {
		_ = ws.Close()
		return
	}
	route := "cf"
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("X-CloudLatch-Route")), "lan") {
		route = "lan"
	}
	log.Printf("[agent] connected device=%s route=%s model=%s target=%s", hello.DeviceID, route, hello.Model, hello.TargetAddr)
	if err := s.Hub.ServeAgent(ws, hello, route); err != nil {
		log.Printf("[agent] disconnected device=%s route=%s err=%v", hello.DeviceID, route, err)
	}
	_, _ = s.Store.UpdateDevice(hello.DeviceID, func(d *store.Device) {
		d.LastSeen = time.Now().Unix()
	})
}

func clientIP(r *http.Request) string {
	if cf := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); cf != "" {
		return cf
	}
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		return strings.TrimSpace(strings.Split(xff, ",")[0])
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (s *Server) handleADBWS(w http.ResponseWriter, r *http.Request) {
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	s.ADB.ServeADBBridge(ws, clientIP(r))
}
