package proto

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"net"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// WSConn adapts a gorilla/websocket.Conn to net.Conn for yamux multiplexing.
// BinaryMessage frames carry yamux traffic; TextMessage frames carry lightweight out-of-band control JSON.
type WSConn struct {
	ws      *websocket.Conn
	readMu  sync.Mutex
	writeMu sync.Mutex
	reader  io.Reader
	onText  func([]byte)
}

func NewWSConn(ws *websocket.Conn) *WSConn {
	return &WSConn{ws: ws}
}

func (c *WSConn) SetTextHandler(fn func([]byte)) {
	c.onText = fn
}

func (c *WSConn) Read(p []byte) (int, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()
	for {
		if c.reader == nil {
			msgType, r, err := c.ws.NextReader()
			if err != nil {
				return 0, err
			}
			if msgType == websocket.TextMessage {
				if raw, rerr := io.ReadAll(io.LimitReader(r, 4096)); rerr == nil && c.onText != nil {
					go c.onText(raw)
				}
				continue
			}
			if msgType != websocket.BinaryMessage {
				continue
			}
			c.reader = r
		}
		n, err := c.reader.Read(p)
		if err == io.EOF {
			c.reader = nil
			if n > 0 {
				return n, nil
			}
			continue
		}
		return n, err
	}
}

func (c *WSConn) Write(p []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := c.ws.WriteMessage(websocket.BinaryMessage, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *WSConn) WriteText(p []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.ws.WriteMessage(websocket.TextMessage, p)
}

func (c *WSConn) WritePing() error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.ws.WriteControl(websocket.PingMessage, []byte("ping"), time.Now().Add(5*time.Second))
}

func (c *WSConn) Close() error                       { return c.ws.Close() }
func (c *WSConn) LocalAddr() net.Addr                { return c.ws.LocalAddr() }
func (c *WSConn) RemoteAddr() net.Addr               { return c.ws.RemoteAddr() }
func (c *WSConn) SetDeadline(t time.Time) error      { _ = c.ws.SetReadDeadline(t); return c.ws.SetWriteDeadline(t) }
func (c *WSConn) SetReadDeadline(t time.Time) error  { return c.ws.SetReadDeadline(t) }
func (c *WSConn) SetWriteDeadline(t time.Time) error { return c.ws.SetWriteDeadline(t) }

// AgentHello is sent as the first JSON text frame from cloudlatch-agent to /ws/agent.
type AgentHello struct {
	DeviceID       string `json:"device_id"`
	Token          string `json:"token"`
	TargetAddr     string `json:"target_addr"` // e.g. "127.0.0.1:5555"
	Model          string `json:"model,omitempty"`
	AndroidVersion string `json:"android_version,omitempty"`
	AgentVersion   string `json:"agent_version,omitempty"`
}

// AgentAck is sent from server back to cloudlatch-agent before switching to yamux.
type AgentAck struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// AgentControl is pushed on-demand over an existing agent WebSocket as a tiny TextMessage frame.
type AgentControl struct {
	Cmd       string `json:"cmd"`                  // "try_lan"
	LANServer string `json:"lan_server,omitempty"` // e.g. "http://192.168.31.157:8792"
}

// ADBHello is sent from cloudlatch-cli to /ws/adb.
type ADBHello struct {
	DeviceID  string `json:"device_id"`
	PublicKey string `json:"public_key"` // base64 raw 32-byte Ed25519 pubkey
	Hostname  string `json:"hostname"`
	CLIVer    string `json:"cli_version,omitempty"`
}

// ADBChallenge is sent from server to cloudlatch-cli.
type ADBChallenge struct {
	Nonce string `json:"nonce,omitempty"` // base64 random 32 bytes
	Error string `json:"error,omitempty"`
}

// ADBAuthProof is sent from cloudlatch-cli to server.
type ADBAuthProof struct {
	Signature string `json:"signature"` // base64 Ed25519 signature over nonce
}

// ADBAuthResult is sent from server to cloudlatch-cli.
type ADBAuthResult struct {
	Status         string `json:"status"` // "approved", "pending", "rejected", "error"
	Message        string `json:"message,omitempty"`
	Fingerprint    string `json:"fingerprint,omitempty"`
	IdleTimeoutSec int    `json:"idle_timeout_sec,omitempty"`
}

// KeyFingerprint returns a short human-readable SHA-256 hex fingerprint for an Ed25519 public key.
func KeyFingerprint(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:8])
}

func ParsePublicKey(b64 string) (ed25519.PublicKey, error) {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(raw) != ed25519.PublicKeySize {
		return nil, io.ErrUnexpectedEOF
	}
	return ed25519.PublicKey(raw), nil
}
