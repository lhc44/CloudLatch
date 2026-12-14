package tunnel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/hashicorp/yamux"
	"github.com/lhc44/CloudLatch/internal/proto"
)

var (
	ErrDeviceOffline = errors.New("device is offline")
	ErrDevicePaused  = errors.New("device is paused")
)

type AgentSession struct {
	DeviceID       string
	TargetAddr     string
	Model          string
	AndroidVersion string
	AgentVersion   string
	Route          string // "lan" or "cf"
	ConnectedAt    int64
	LoopbackAddr   string
	ActiveStreams  int64

	ws       *proto.WSConn
	mux      *yamux.Session
	listener net.Listener
	cancel   context.CancelFunc
	mu       sync.Mutex
}

func (a *AgentSession) OpenStream() (net.Conn, error) {
	if a.mux == nil || a.mux.IsClosed() {
		return nil, ErrDeviceOffline
	}
	return a.mux.Open()
}

func (a *AgentSession) Close() {
	if a.cancel != nil {
		a.cancel()
	}
	if a.listener != nil {
		_ = a.listener.Close()
	}
	if a.mux != nil {
		_ = a.mux.Close()
	}
	if a.ws != nil {
		_ = a.ws.Close()
	}
}

type Hub struct {
	mu       sync.RWMutex
	sessions map[string]*AgentSession
	onChange func()
}

func NewHub(onChange func()) *Hub {
	return &Hub{
		sessions: map[string]*AgentSession{},
		onChange: onChange,
	}
}

type OnlineInfo struct {
	Online         bool   `json:"online"`
	Route          string `json:"route,omitempty"` // "lan" or "cf"
	ConnectedAt    int64  `json:"connected_at,omitempty"`
	LoopbackAddr   string `json:"loopback_addr,omitempty"`
	Model          string `json:"model,omitempty"`
	AndroidVersion string `json:"android_version,omitempty"`
	ActiveStreams  int64  `json:"active_streams"`
}

func (h *Hub) Status(deviceID string) OnlineInfo {
	h.mu.RLock()
	sess, ok := h.sessions[deviceID]
	h.mu.RUnlock()
	if !ok || sess.mux.IsClosed() {
		return OnlineInfo{Online: false}
	}
	sess.mu.Lock()
	active := sess.ActiveStreams
	sess.mu.Unlock()
	return OnlineInfo{
		Online:         true,
		Route:          sess.Route,
		ConnectedAt:    sess.ConnectedAt,
		LoopbackAddr:   sess.LoopbackAddr,
		Model:          sess.Model,
		AndroidVersion: sess.AndroidVersion,
		ActiveStreams:  active,
	}
}

func (h *Hub) Get(deviceID string) (*AgentSession, error) {
	h.mu.RLock()
	sess, ok := h.sessions[deviceID]
	h.mu.RUnlock()
	if !ok || sess.mux.IsClosed() {
		return nil, ErrDeviceOffline
	}
	return sess, nil
}

// SendControl pushes a tiny out-of-band TextMessage control frame to a connected agent.
func (h *Hub) SendControl(deviceID string, ctrl proto.AgentControl) error {
	sess, err := h.Get(deviceID)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(ctrl)
	if err != nil {
		return err
	}
	return sess.ws.WriteText(raw)
}

func (h *Hub) Disconnect(deviceID string) {
	h.mu.Lock()
	sess, ok := h.sessions[deviceID]
	if ok {
		delete(h.sessions, deviceID)
	}
	h.mu.Unlock()
	if ok {
		sess.Close()
		if h.onChange != nil {
			h.onChange()
		}
	}
}

// ServeAgent registers a remote phone WebSocket connection, starts an on-demand
// loopback listener for the server's isolated ADB daemon, and blocks until closed.
func (h *Hub) ServeAgent(ws *websocket.Conn, hello proto.AgentHello, route string) error {
	if route == "" {
		route = "cf"
	}
	readTimeout := 75 * time.Second
	if route == "lan" {
		readTimeout = 25 * time.Second
	}
	ws.SetReadLimit(4 * 1024 * 1024)
	ws.SetPongHandler(func(string) error {
		return ws.SetReadDeadline(time.Now().Add(readTimeout))
	})
	_ = ws.SetReadDeadline(time.Now().Add(readTimeout))

	wsConn := proto.NewWSConn(ws)
	cfg := yamux.DefaultConfig()
	cfg.EnableKeepAlive = false // We use lightweight WebSocket Ping (30s) to keep Cloudflare alive
	cfg.LogOutput = io.Discard

	mux, err := yamux.Client(wsConn, cfg)
	if err != nil {
		return fmt.Errorf("yamux client init: %w", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = mux.Close()
		return fmt.Errorf("loopback listen: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	sess := &AgentSession{
		DeviceID:       hello.DeviceID,
		TargetAddr:     hello.TargetAddr,
		Model:          hello.Model,
		AndroidVersion: hello.AndroidVersion,
		AgentVersion:   hello.AgentVersion,
		Route:          route,
		ConnectedAt:    time.Now().Unix(),
		LoopbackAddr:   ln.Addr().String(),
		ws:             wsConn,
		mux:            mux,
		listener:       ln,
		cancel:         cancel,
	}

	// Replace any previous stale session for this device.
	h.mu.Lock()
	old := h.sessions[hello.DeviceID]
	h.sessions[hello.DeviceID] = sess
	h.mu.Unlock()
	if old != nil {
		old.Close()
	}
	if h.onChange != nil {
		h.onChange()
	}

	// Standby WebSocket Ping loop (30s on Cloudflare, 10s on LAN for faster failover when leaving Wi-Fi).
	pingInterval := 30 * time.Second
	if route == "lan" {
		pingInterval = 10 * time.Second
	}
	go func() {
		ticker := time.NewTicker(pingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := wsConn.WritePing(); err != nil {
					sess.Close()
					return
				}
			}
		}
	}()

	// Accept loopback TCP connections from local ADB server and open on-demand yamux streams.
	go func() {
		for {
			localConn, err := ln.Accept()
			if err != nil {
				return
			}
			go h.bridgeLoopback(sess, localConn)
		}
	}()

	<-mux.CloseChan()
	sess.Close()

	h.mu.Lock()
	if h.sessions[hello.DeviceID] == sess {
		delete(h.sessions, hello.DeviceID)
	}
	h.mu.Unlock()
	if h.onChange != nil {
		h.onChange()
	}
	return nil
}

func (h *Hub) bridgeLoopback(sess *AgentSession, local net.Conn) {
	defer local.Close()
	remote, err := sess.OpenStream()
	if err != nil {
		log.Printf("[hub] open stream for %s failed: %v", sess.DeviceID, err)
		return
	}
	defer remote.Close()

	sess.mu.Lock()
	sess.ActiveStreams++
	sess.mu.Unlock()
	defer func() {
		sess.mu.Lock()
		sess.ActiveStreams--
		sess.mu.Unlock()
	}()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(remote, local)
		_ = remote.Close()
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(local, remote)
		_ = local.Close()
	}()
	wg.Wait()
}
