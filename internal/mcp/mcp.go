package mcp

import (
	"bytes"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lhc44/CloudLatch/internal/adb"
	"github.com/lhc44/CloudLatch/internal/store"
	"github.com/lhc44/CloudLatch/internal/tunnel"
)

const (
	MaxLogs       = 50
	MaxShellBytes = 8192
)

type CallLog struct {
	Time       int64  `json:"time"`
	KeyName    string `json:"key_name,omitempty"`
	Tool       string `json:"tool"`
	DeviceID   string `json:"device_id,omitempty"`
	Summary    string `json:"summary,omitempty"`
	OK         bool   `json:"ok"`
	DurationMs int64  `json:"duration_ms"`
	RemoteIP   string `json:"remote_ip,omitempty"`
}

type Server struct {
	Store *store.Store
	Hub   *tunnel.Hub
	ADB   *adb.Manager

	logMu sync.Mutex
	logs  []CallLog
}

func New(st *store.Store, hub *tunnel.Hub, adbMgr *adb.Manager) *Server {
	return &Server{
		Store: st,
		Hub:   hub,
		ADB:   adbMgr,
		logs:  make([]CallLog, 0, MaxLogs),
	}
}

func (m *Server) appendLog(entry CallLog) {
	m.logMu.Lock()
	defer m.logMu.Unlock()
	if len(m.logs) >= MaxLogs {
		copy(m.logs, m.logs[1:])
		m.logs[len(m.logs)-1] = entry
	} else {
		m.logs = append(m.logs, entry)
	}
}

func (m *Server) ListLogs() []CallLog {
	m.logMu.Lock()
	defer m.logMu.Unlock()
	// Return newest first
	out := make([]CallLog, len(m.logs))
	for i := range m.logs {
		out[i] = m.logs[len(m.logs)-1-i]
	}
	return out
}

func (m *Server) ClearLogs() {
	m.logMu.Lock()
	defer m.logMu.Unlock()
	m.logs = m.logs[:0]
}

func writeCORS(w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, Mcp-Session-Id, MCP-Protocol-Version")
	w.Header().Set("Access-Control-Expose-Headers", "Mcp-Session-Id")
}

func (m *Server) authorize(r *http.Request) (*store.MCPKey, string) {
	cfg := m.Store.Settings()
	if !cfg.MCPEnabled {
		return nil, "MCP 服务未开启"
	}

	var supplied string
	// 1. Authorization: Bearer <token>
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		supplied = strings.TrimSpace(auth[7:])
	}
	// 2. URL path /mcp/<token>
	if supplied == "" {
		rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/mcp"), "/")
		if rest != "" {
			supplied = strings.Split(rest, "/")[0]
		}
	}
	// 3. Query ?token=<token>
	if supplied == "" {
		supplied = strings.TrimSpace(r.URL.Query().Get("token"))
	}
	if supplied == "" {
		return nil, "MCP 鉴权失败（缺少 Token）"
	}

	keys := m.Store.ListMCPKeys()
	for i := range keys {
		k := keys[i]
		if k.Token != "" && subtle.ConstantTimeCompare([]byte(supplied), []byte(k.Token)) == 1 {
			if k.Disabled {
				return nil, "该 MCP 密钥已被禁用"
			}
			return &k, ""
		}
	}
	return nil, "MCP 鉴权失败（Token 无效或已删除）"
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string    `json:"jsonrpc"`
	ID      any       `json:"id,omitempty"`
	Result  any       `json:"result,omitempty"`
	Error   *rpcError `json:"error,omitempty"`
}

func writeRPC(w http.ResponseWriter, code int, resp rpcResponse) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(resp)
}

func clientIPFromReq(r *http.Request) string {
	if cf := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); cf != "" {
		return cf
	}
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		return strings.TrimSpace(strings.Split(xff, ",")[0])
	}
	return r.RemoteAddr
}

func (m *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	writeCORS(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	key, msg := m.authorize(r)
	if key == nil {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		code := http.StatusUnauthorized
		if msg == "MCP 服务未开启" || msg == "该 MCP 密钥已被禁用" {
			code = http.StatusForbidden
		}
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
		return
	}
	if r.Method == http.MethodDelete {
		m.ADB.CloseAllWarmWorkers()
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST, DELETE, OPTIONS")
		http.Error(w, "Method Not Allowed (use POST for MCP Streamable HTTP)", http.StatusMethodNotAllowed)
		return
	}

	var req rpcRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2*1024*1024)).Decode(&req); err != nil {
		writeRPC(w, http.StatusBadRequest, rpcResponse{
			JSONRPC: "2.0",
			Error:   &rpcError{Code: -32700, Message: "invalid JSON-RPC request"},
		})
		return
	}

	// JSON-RPC Notification (no id) -> 202 Accepted
	if req.ID == nil && strings.HasPrefix(req.Method, "notifications/") {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		ver := p.ProtocolVersion
		if ver == "" {
			ver = "2025-03-26"
		}
		w.Header().Set("Mcp-Session-Id", store.RandomHex(8))
		writeRPC(w, http.StatusOK, rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": ver,
				"capabilities": map[string]any{
					"tools": map[string]any{"listChanged": false},
				},
				"serverInfo": map[string]any{
					"name":    "CloudLatch",
					"version": "1.0.0",
				},
			},
		})

	case "ping":
		writeRPC(w, http.StatusOK, rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}})

	case "resources/list":
		writeRPC(w, http.StatusOK, rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{"resources": []any{}}})

	case "prompts/list":
		writeRPC(w, http.StatusOK, rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{"prompts": []any{}}})

	case "tools/list":
		writeRPC(w, http.StatusOK, rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{"tools": m.toolDefinitions(key.AllowShell)},
		})

	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil || p.Name == "" {
			writeRPC(w, http.StatusBadRequest, rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &rpcError{Code: -32602, Message: "invalid tools/call params"},
			})
			return
		}
		started := time.Now()
		res, devID, summary, ok := m.callTool(key, p.Name, p.Arguments)
		m.Store.TouchMCPKeyUsed(key.ID)
		m.appendLog(CallLog{
			Time:       started.Unix(),
			KeyName:    key.Name,
			Tool:       p.Name,
			DeviceID:   devID,
			Summary:    summary,
			OK:         ok,
			DurationMs: time.Since(started).Milliseconds(),
			RemoteIP:   clientIPFromReq(r),
		})
		writeRPC(w, http.StatusOK, rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  res,
		})

	default:
		writeRPC(w, http.StatusOK, rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32601, Message: "method not found: " + req.Method},
		})
	}
}

func (m *Server) toolDefinitions(allowShell bool) []map[string]any {
	tools := []map[string]any{
		{
			"name":        "list_devices",
			"description": "List all Android devices registered in CloudLatch with online status, route (lan/cf), model, and Android version.",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
		},
		{
			"name":        "phone_status",
			"description": "Query battery level, charging state, temperature, screen on/off, and lock screen state of an Android device.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"device_id": map[string]any{"type": "string", "description": "Target device ID (optional if only one device is online)"},
				},
			},
		},
		{
			"name":        "phone_screenshot",
			"description": "Capture the Android screen and return a compressed JPEG image (standard MCP image block) plus original screen resolution (width x height). For ultra-fast text-only automation without images, set ui_only=true to return the 50ms UI tree instead. If your MCP host omits image blocks, set include_base64=true.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"device_id":      map[string]any{"type": "string", "description": "Target device ID (optional if only one device is online)"},
					"max_width":      map[string]any{"type": "integer", "description": "Max image width in pixels (default 720, range 320-1080)"},
					"include_base64": map[string]any{"type": "boolean", "description": "Set true only if your client cannot read MCP image blocks; embeds base64 JPEG in text instead."},
					"ui_only":        map[string]any{"type": "boolean", "description": "Set true for ultra-fast mode: skip image capture completely and return the live UI tree (~50ms warm)."},
				},
			},
		},
		{
			"name":        "phone_ui_tree",
			"description": "Dump the current Android UI hierarchy (~50ms when warm) and return a compact JSON list of visible/clickable elements with text, desc, id, and center (cx, cy) coordinates.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"device_id": map[string]any{"type": "string", "description": "Target device ID (optional if only one device is online)"},
					"limit":     map[string]any{"type": "integer", "description": "Max UI nodes to return (default 120, range 10-300)"},
				},
			},
		},
		{
			"name":        "phone_tap",
			"description": "Tap a screen coordinate (x, y) in the phone's native pixel resolution. Set return_ui_tree=true to immediately receive the updated UI tree in the same call (saves a full round-trip).",
			"inputSchema": map[string]any{
				"type":     "object",
				"required": []string{"x", "y"},
				"properties": map[string]any{
					"device_id":      map[string]any{"type": "string"},
					"x":              map[string]any{"type": "integer"},
					"y":              map[string]any{"type": "integer"},
					"return_ui_tree": map[string]any{"type": "boolean", "description": "If true, wait wait_ms and append the updated UI tree JSON in the response."},
					"wait_ms":        map[string]any{"type": "integer", "description": "Delay in ms before dumping UI tree when return_ui_tree=true (default 250, max 2000)."},
				},
			},
		},
		{
			"name":        "phone_swipe",
			"description": "Swipe from (x1, y1) to (x2, y2) in the phone's native pixel resolution. Set return_ui_tree=true to immediately receive the updated UI tree in the same call.",
			"inputSchema": map[string]any{
				"type":     "object",
				"required": []string{"x1", "y1", "x2", "y2"},
				"properties": map[string]any{
					"device_id":      map[string]any{"type": "string"},
					"x1":             map[string]any{"type": "integer"},
					"y1":             map[string]any{"type": "integer"},
					"x2":             map[string]any{"type": "integer"},
					"y2":             map[string]any{"type": "integer"},
					"duration_ms":    map[string]any{"type": "integer", "description": "Swipe duration in ms (default 300)"},
					"return_ui_tree": map[string]any{"type": "boolean", "description": "If true, wait wait_ms and append the updated UI tree JSON in the response."},
					"wait_ms":        map[string]any{"type": "integer", "description": "Delay in ms before dumping UI tree when return_ui_tree=true (default 250, max 2000)."},
				},
			},
		},
		{
			"name":        "phone_key",
			"description": "Send a hardware/navigation key to the phone: wake, sleep, back, home, recent, enter, vol_up, vol_down. Set return_ui_tree=true to immediately receive the updated UI tree in the same call.",
			"inputSchema": map[string]any{
				"type":     "object",
				"required": []string{"key"},
				"properties": map[string]any{
					"device_id":      map[string]any{"type": "string"},
					"key":            map[string]any{"type": "string", "enum": []string{"wake", "sleep", "back", "home", "recent", "enter", "vol_up", "vol_down"}},
					"return_ui_tree": map[string]any{"type": "boolean", "description": "If true, wait wait_ms and append the updated UI tree JSON in the response."},
					"wait_ms":        map[string]any{"type": "integer", "description": "Delay in ms before dumping UI tree when return_ui_tree=true (default 250, max 2000)."},
				},
			},
		},
	}
	if allowShell {
		tools = append(tools, map[string]any{
			"name":        "phone_shell",
			"description": "Execute a custom adb shell command on the Android device (output capped at 8KB, 15s timeout).",
			"inputSchema": map[string]any{
				"type":     "object",
				"required": []string{"command"},
				"properties": map[string]any{
					"device_id": map[string]any{"type": "string"},
					"command":   map[string]any{"type": "string", "description": "Shell command to run on the phone"},
				},
			},
		})
	}
	return tools
}

func argStr(args map[string]any, key string) string {
	if args == nil {
		return ""
	}
	if v, ok := args[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func argBool(args map[string]any, key string) bool {
	if args == nil {
		return false
	}
	switch v := args[key].(type) {
	case bool:
		return v
	case string:
		return strings.EqualFold(strings.TrimSpace(v), "true") || strings.TrimSpace(v) == "1"
	}
	return false
}

func argInt(args map[string]any, key string, def int) int {
	if args == nil {
		return def
	}
	switch v := args[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return n
		}
	}
	return def
}

func keyAllowsDevice(key *store.MCPKey, deviceID string) bool {
	if key == nil || len(key.AllowedDevices) == 0 {
		return true
	}
	for _, id := range key.AllowedDevices {
		if id == deviceID {
			return true
		}
	}
	return false
}

func (m *Server) resolveDeviceID(key *store.MCPKey, raw string) (string, error) {
	if raw != "" {
		if !keyAllowsDevice(key, raw) {
			return "", fmt.Errorf("当前 MCP 密钥无权访问设备 %s", raw)
		}
		return raw, nil
	}
	devs := m.Store.ListDevices()
	var online []string
	for _, d := range devs {
		if !keyAllowsDevice(key, d.ID) {
			continue
		}
		if m.Hub.Status(d.ID).Online {
			online = append(online, d.ID)
		}
	}
	if len(online) == 1 {
		return online[0], nil
	}
	if len(online) == 0 {
		return "", fmt.Errorf("当前没有已授权的在线设备")
	}
	return "", fmt.Errorf("有多台已授权在线设备 (%s)，请指定 device_id", strings.Join(online, ", "))
}

func textResult(msg string, isErr bool) map[string]any {
	r := map[string]any{
		"content": []map[string]any{{"type": "text", "text": msg}},
	}
	if isErr {
		r["isError"] = true
	}
	return r
}

var mcpKeyMap = map[string]string{
	"wake":     "KEYCODE_WAKEUP",
	"sleep":    "KEYCODE_SLEEP",
	"back":     "KEYCODE_BACK",
	"home":     "KEYCODE_HOME",
	"recent":   "KEYCODE_APP_SWITCH",
	"enter":    "KEYCODE_ENTER",
	"vol_up":   "KEYCODE_VOLUME_UP",
	"vol_down": "KEYCODE_VOLUME_DOWN",
}

func (m *Server) callTool(key *store.MCPKey, name string, args map[string]any) (map[string]any, string, string, bool) {
	if name == "list_devices" {
		devs := m.Store.ListDevices()
		var rows []map[string]any
		for _, d := range devs {
			if !keyAllowsDevice(key, d.ID) {
				continue
			}
			info := m.Hub.Status(d.ID)
			rows = append(rows, map[string]any{
				"id":              d.ID,
				"name":            d.Name,
				"online":          info.Online,
				"route":           info.Route,
				"model":           d.Model,
				"android_version": d.AndroidVersion,
				"paused":          d.Paused,
			})
		}
		b, _ := json.MarshalIndent(rows, "", "  ")
		return textResult(string(b), false), "", fmt.Sprintf("%d devices", len(rows)), true
	}

	devID, err := m.resolveDeviceID(key, argStr(args, "device_id"))
	if err != nil {
		return textResult(err.Error(), true), "", err.Error(), false
	}

	switch name {
	case "phone_status":
		st, err := m.ADB.QueryPhoneStatus(devID)
		if err != nil {
			return textResult(err.Error(), true), devID, err.Error(), false
		}
		b, _ := json.Marshal(st)
		return textResult(string(b), false), devID, fmt.Sprintf("bat=%d%% screen=%v", st.BatteryLevel, st.ScreenOn), true

	case "phone_screenshot":
		if argBool(args, "ui_only") {
			jsonOut, mode, err := m.fetchUITree(devID, 120)
			if err != nil {
				return textResult("获取 UI 树失败: "+err.Error(), true), devID, err.Error(), false
			}
			return textResult(jsonOut, false), devID, "ui_only(" + mode + ")", true
		}
		maxW := argInt(args, "max_width", 720)
		if maxW < 320 {
			maxW = 320
		}
		if maxW > 1080 {
			maxW = 1080
		}
		pngBytes, err := m.ADB.ExecRaw(devID, 15*time.Second, "exec-out", "screencap", "-p")
		if err != nil {
			return textResult("截屏失败: "+err.Error(), true), devID, err.Error(), false
		}
		img, _, err := image.Decode(bytes.NewReader(pngBytes))
		if err != nil {
			return textResult("解析截屏 PNG 失败: "+err.Error(), true), devID, err.Error(), false
		}
		origBounds := img.Bounds()
		origW, origH := origBounds.Dx(), origBounds.Dy()
		scaled := downscaleImage(img, maxW)
		var jpg bytes.Buffer
		if err := jpeg.Encode(&jpg, scaled, &jpeg.Options{Quality: 72}); err != nil {
			return textResult("JPEG 压缩失败: "+err.Error(), true), devID, err.Error(), false
		}
		b64 := base64.StdEncoding.EncodeToString(jpg.Bytes())
		summary := fmt.Sprintf("%dx%d -> %dKB JPEG", origW, origH, jpg.Len()/1024)
		header := fmt.Sprintf("Native screen resolution: %dx%d (use these coordinates for phone_tap/phone_swipe). Compressed size: %d KB.", origW, origH, jpg.Len()/1024)
		if argBool(args, "include_base64") {
			return textResult(header+"\ndata:image/jpeg;base64,"+b64, false), devID, summary + " (text-b64)", true
		}
		return map[string]any{
			"content": []map[string]any{
				{"type": "text", "text": header},
				{"type": "image", "data": b64, "mimeType": "image/jpeg"},
			},
		}, devID, summary, true

	case "phone_ui_tree":
		limit := argInt(args, "limit", 120)
		if limit < 10 {
			limit = 10
		}
		if limit > 300 {
			limit = 300
		}
		jsonOut, mode, err := m.fetchUITree(devID, limit)
		if err != nil {
			return textResult("获取 UI 树失败: "+err.Error(), true), devID, err.Error(), false
		}
		return textResult(jsonOut, false), devID, mode, true

	case "phone_tap":
		x, y := argInt(args, "x", -1), argInt(args, "y", -1)
		if x < 0 || y < 0 {
			return textResult("无效坐标 x/y", true), devID, "invalid coords", false
		}
		if _, err := m.ADB.ExecWarmShell(devID, 10*time.Second, fmt.Sprintf("input tap %d %d", x, y)); err != nil {
			return textResult(err.Error(), true), devID, err.Error(), false
		}
		s := fmt.Sprintf("tap(%d,%d)", x, y)
		return m.maybeAttachUITree(devID, args, "OK: "+s, s)

	case "phone_swipe":
		x1, y1 := argInt(args, "x1", -1), argInt(args, "y1", -1)
		x2, y2 := argInt(args, "x2", -1), argInt(args, "y2", -1)
		dur := argInt(args, "duration_ms", 300)
		if dur < 50 {
			dur = 50
		}
		if dur > 2000 {
			dur = 2000
		}
		if x1 < 0 || y1 < 0 || x2 < 0 || y2 < 0 {
			return textResult("无效滑动坐标", true), devID, "invalid coords", false
		}
		if _, err := m.ADB.ExecWarmShell(devID, 10*time.Second, fmt.Sprintf("input swipe %d %d %d %d %d", x1, y1, x2, y2, dur)); err != nil {
			return textResult(err.Error(), true), devID, err.Error(), false
		}
		s := fmt.Sprintf("swipe(%d,%d->%d,%d %dms)", x1, y1, x2, y2, dur)
		return m.maybeAttachUITree(devID, args, "OK: "+s, s)

	case "phone_key":
		key := strings.ToLower(argStr(args, "key"))
		code, ok := mcpKeyMap[key]
		if !ok {
			return textResult("不支持的按键: "+key, true), devID, "bad key", false
		}
		if _, err := m.ADB.ExecWarmShell(devID, 10*time.Second, "input keyevent "+code); err != nil {
			return textResult(err.Error(), true), devID, err.Error(), false
		}
		return m.maybeAttachUITree(devID, args, "OK: key "+key, "key="+key)

	case "phone_shell":
		if !key.AllowShell {
			return textResult("当前 MCP 密钥未开启 phone_shell 权限（请在 CloudLatch 网页为该密钥开启 Shell）", true), devID, "shell disabled", false
		}
		cmdStr := argStr(args, "command")
		if cmdStr == "" {
			return textResult("command 不能为空", true), devID, "empty cmd", false
		}
		out, err := m.ADB.ExecWarmShell(devID, 15*time.Second, cmdStr)
		if len(out) > MaxShellBytes {
			out = out[:MaxShellBytes] + "\n...[truncated]"
		}
		shortCmd := cmdStr
		if len(shortCmd) > 60 {
			shortCmd = shortCmd[:60] + "..."
		}
		if err != nil {
			return textResult(fmt.Sprintf("error: %v\n%s", err, out), true), devID, shortCmd, false
		}
		if out == "" {
			out = "(empty output)"
		}
		return textResult(out, false), devID, shortCmd, true

	default:
		return textResult("未知工具: "+name, true), devID, "unknown tool", false
	}
}

func (m *Server) fetchUITree(devID string, limit int) (string, string, error) {
	if fastJSON, err := m.ADB.DumpUITreeFast(devID, limit); err == nil && fastJSON != "" {
		return fastJSON, "fast-daemon", nil
	}
	xmlOut, err := m.ADB.ExecWarmShell(devID, 15*time.Second, "uiautomator dump --compressed /data/local/tmp/cl_ui.xml >/dev/null 2>&1 && cat /data/local/tmp/cl_ui.xml && rm -f /data/local/tmp/cl_ui.xml")
	if err != nil {
		return "", "", err
	}
	nodes := parseCompactUITree(xmlOut, limit)
	b, _ := json.Marshal(nodes)
	return string(b), fmt.Sprintf("dump(%d)", len(nodes)), nil
}

func (m *Server) maybeAttachUITree(devID string, args map[string]any, okMsg, summary string) (map[string]any, string, string, bool) {
	if !argBool(args, "return_ui_tree") {
		return textResult(okMsg, false), devID, summary, true
	}
	waitMs := argInt(args, "wait_ms", 250)
	if waitMs < 0 {
		waitMs = 0
	}
	if waitMs > 2000 {
		waitMs = 2000
	}
	if waitMs > 0 {
		time.Sleep(time.Duration(waitMs) * time.Millisecond)
	}
	jsonOut, mode, err := m.fetchUITree(devID, 120)
	if err != nil {
		return textResult(okMsg+"\n(ui_tree fallback error: "+err.Error()+")", false), devID, summary + "+ui_err", true
	}
	return textResult(okMsg+"\n"+jsonOut, false), devID, summary + "+" + mode, true
}

func downscaleImage(src image.Image, maxW int) image.Image {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= maxW || w <= 0 || h <= 0 {
		return src
	}
	nw := maxW
	nh := h * nw / w
	if nh < 1 {
		nh = 1
	}
	dst := image.NewRGBA(image.Rect(0, 0, nw, nh))
	switch s := src.(type) {
	case *image.NRGBA:
		for y := 0; y < nh; y++ {
			sy := b.Min.Y + y*h/nh
			sRow := (sy - s.Rect.Min.Y) * s.Stride
			dRow := y * dst.Stride
			for x := 0; x < nw; x++ {
				sx := b.Min.X + x*w/nw
				si := sRow + (sx-s.Rect.Min.X)*4
				di := dRow + x*4
				copy(dst.Pix[di:di+4], s.Pix[si:si+4])
			}
		}
	case *image.RGBA:
		for y := 0; y < nh; y++ {
			sy := b.Min.Y + y*h/nh
			sRow := (sy - s.Rect.Min.Y) * s.Stride
			dRow := y * dst.Stride
			for x := 0; x < nw; x++ {
				sx := b.Min.X + x*w/nw
				si := sRow + (sx-s.Rect.Min.X)*4
				di := dRow + x*4
				copy(dst.Pix[di:di+4], s.Pix[si:si+4])
			}
		}
	default:
		for y := 0; y < nh; y++ {
			sy := b.Min.Y + y*h/nh
			for x := 0; x < nw; x++ {
				sx := b.Min.X + x*w/nw
				dst.Set(x, y, src.At(sx, sy))
			}
		}
	}
	return dst
}

type uiNode struct {
	Text      string `json:"text,omitempty"`
	Desc      string `json:"desc,omitempty"`
	ID        string `json:"id,omitempty"`
	Clickable bool   `json:"clickable,omitempty"`
	CX        int    `json:"cx"`
	CY        int    `json:"cy"`
	Bounds    string `json:"bounds"`
}

var reBounds = regexp.MustCompile(`\[(\d+),(\d+)\]\[(\d+),(\d+)\]`)

func parseCompactUITree(rawXML string, limit int) []uiNode {
	idx := strings.Index(rawXML, "<hierarchy")
	if idx >= 0 {
		rawXML = rawXML[idx:]
	}
	dec := xml.NewDecoder(strings.NewReader(rawXML))
	var out []uiNode
	for len(out) < limit {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		se, ok := tok.(xml.StartElement)
		if !ok || se.Name.Local != "node" {
			continue
		}
		var text, desc, resID, bounds string
		var clickable bool
		for _, a := range se.Attr {
			switch a.Name.Local {
			case "text":
				text = strings.TrimSpace(a.Value)
			case "content-desc":
				desc = strings.TrimSpace(a.Value)
			case "resource-id":
				if p := strings.LastIndex(a.Value, "/"); p >= 0 {
					resID = a.Value[p+1:]
				} else {
					resID = a.Value
				}
			case "clickable":
				clickable = a.Value == "true"
			case "bounds":
				bounds = a.Value
			}
		}
		if text == "" && desc == "" && !clickable {
			continue
		}
		m := reBounds.FindStringSubmatch(bounds)
		if len(m) != 5 {
			continue
		}
		x1, _ := strconv.Atoi(m[1])
		y1, _ := strconv.Atoi(m[2])
		x2, _ := strconv.Atoi(m[3])
		y2, _ := strconv.Atoi(m[4])
		if x2 <= x1 || y2 <= y1 {
			continue
		}
		out = append(out, uiNode{
			Text:      text,
			Desc:      desc,
			ID:        resID,
			Clickable: clickable,
			CX:        (x1 + x2) / 2,
			CY:        (y1 + y2) / 2,
			Bounds:    bounds,
		})
	}
	return out
}
