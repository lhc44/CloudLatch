package adb

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lhc44/CloudLatch/internal/store"
)

const WarmShellIdleTTL = 10 * time.Minute

type WarmShellInfo struct {
	DeviceID     string `json:"device_id"`
	StartedAt    int64  `json:"started_at"`
	LastUsedAt   int64  `json:"last_used_at"`
	RemainingSec int64  `json:"remaining_sec"`
}

type warmShell struct {
	deviceID string
	serial   string
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	reader   *bufio.Reader

	mu       sync.Mutex
	started  time.Time
	lastUsed time.Time
	closed   bool
}

func (m *Manager) startWarmShellLocked(deviceID, serial string) (*warmShell, error) {
	base := m.BaseArgs(serial)
	full := append(base[1:], "shell")
	cmd := exec.Command(base[0], full...)
	cmd.Env = m.Env()

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	cmd.Stderr = cmd.Stdout

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, err
	}
	now := time.Now()
	ws := &warmShell{
		deviceID: deviceID,
		serial:   serial,
		cmd:      cmd,
		stdin:    stdin,
		reader:   bufio.NewReaderSize(stdout, 64*1024),
		started:  now,
		lastUsed: now,
	}
	return ws, nil
}

func (ws *warmShell) close() {
	ws.mu.Lock()
	if ws.closed {
		ws.mu.Unlock()
		return
	}
	ws.closed = true
	ws.mu.Unlock()

	_, _ = io.WriteString(ws.stdin, "exit\n")
	_ = ws.stdin.Close()
	if ws.cmd != nil && ws.cmd.Process != nil {
		done := make(chan struct{})
		go func() {
			_ = ws.cmd.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(400 * time.Millisecond):
			_ = ws.cmd.Process.Kill()
			<-done
		}
	}
}

func (ws *warmShell) exec(timeout time.Duration, command string) (string, error) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	if ws.closed {
		return "", errors.New("warm shell closed")
	}

	sentinel := "__CL_DONE_" + store.RandomHex(6) + "_"
	payload := command + "\nprintf '" + sentinel + "%d\\n' $?\n"
	if _, err := io.WriteString(ws.stdin, payload); err != nil {
		return "", err
	}

	type readRes struct {
		out  string
		code int
		err  error
	}
	ch := make(chan readRes, 1)
	go func() {
		var sb strings.Builder
		for {
			line, err := ws.reader.ReadString('\n')
			if err != nil {
				ch <- readRes{out: sb.String(), err: err}
				return
			}
			trimmed := strings.TrimRight(line, "\r\n")
			if idx := strings.Index(trimmed, sentinel); idx >= 0 {
				if idx > 0 {
					sb.WriteString(trimmed[:idx])
				}
				codeStr := strings.TrimSpace(trimmed[idx+len(sentinel):])
				code, _ := strconv.Atoi(codeStr)
				ch <- readRes{out: sb.String(), code: code}
				return
			}
			sb.WriteString(line)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	select {
	case <-ctx.Done():
		return "", errors.New("命令执行超时")
	case r := <-ch:
		if r.err != nil {
			return r.out, r.err
		}
		ws.lastUsed = time.Now()
		if r.code != 0 {
			return r.out, fmt.Errorf("exit status %d", r.code)
		}
		return r.out, nil
	}
}

// ExecWarmShell runs a shell command over a per-device persistent warm adb shell.
// Cold-starts on first call, auto-renews a 10-minute idle TTL on every call,
// and self-terminates cleanly after 10 minutes of inactivity.
func (m *Manager) ExecWarmShell(deviceID string, timeout time.Duration, command string) (string, error) {
	serial, err := m.EnsureConnected(deviceID)
	if err != nil {
		return "", err
	}

	ws, err := m.getOrCreateWarmShell(deviceID, serial)
	if err != nil {
		return m.ExecShell(deviceID, timeout, command)
	}

	out, err := ws.exec(timeout, command)
	if err != nil && !strings.HasPrefix(err.Error(), "exit status ") {
		// Transport / pipe error: tear down stale warm shell and retry once on a fresh one.
		m.CloseWarmShell(deviceID)
		m.invalidateSerial(deviceID)
		serial2, cerr := m.EnsureConnected(deviceID)
		if cerr != nil {
			return "", cerr
		}
		ws2, werr := m.getOrCreateWarmShell(deviceID, serial2)
		if werr != nil {
			return m.ExecShell(deviceID, timeout, command)
		}
		out, err = ws2.exec(timeout, command)
		if err != nil && !strings.HasPrefix(err.Error(), "exit status ") {
			m.CloseWarmShell(deviceID)
			m.invalidateSerial(deviceID)
		}
	}
	return out, err
}

func (m *Manager) getOrCreateWarmShell(deviceID, serial string) (*warmShell, error) {
	m.mu.Lock()
	ws := m.warmShells[deviceID]
	if ws != nil && ws.serial == serial {
		m.mu.Unlock()
		return ws, nil
	}
	if ws != nil {
		delete(m.warmShells, deviceID)
	}
	m.mu.Unlock()

	if ws != nil {
		ws.close()
	}

	fresh, err := m.startWarmShellLocked(deviceID, serial)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	if prev := m.warmShells[deviceID]; prev != nil {
		delete(m.warmShells, deviceID)
		go prev.close()
	}
	m.warmShells[deviceID] = fresh
	m.mu.Unlock()
	return fresh, nil
}

func (m *Manager) CloseWarmShell(deviceID string) {
	m.mu.Lock()
	ws := m.warmShells[deviceID]
	if ws != nil {
		delete(m.warmShells, deviceID)
	}
	m.mu.Unlock()
	if ws != nil {
		ws.close()
	}
}

func (m *Manager) CloseAllWarmShells() {
	m.mu.Lock()
	list := make([]*warmShell, 0, len(m.warmShells))
	for k, ws := range m.warmShells {
		list = append(list, ws)
		delete(m.warmShells, k)
	}
	m.mu.Unlock()
	for _, ws := range list {
		ws.close()
	}
}

func (m *Manager) ListWarmShells() []WarmShellInfo {
	m.mu.Lock()
	list := make([]*warmShell, 0, len(m.warmShells))
	for _, ws := range m.warmShells {
		list = append(list, ws)
	}
	m.mu.Unlock()

	now := time.Now()
	out := make([]WarmShellInfo, 0, len(list))
	for _, ws := range list {
		ws.mu.Lock()
		if !ws.closed {
			rem := int64((WarmShellIdleTTL - now.Sub(ws.lastUsed)).Seconds())
			if rem < 0 {
				rem = 0
			}
			out = append(out, WarmShellInfo{
				DeviceID:     ws.deviceID,
				StartedAt:    ws.started.Unix(),
				LastUsedAt:   ws.lastUsed.Unix(),
				RemainingSec: rem,
			})
		}
		ws.mu.Unlock()
	}
	return out
}

func (m *Manager) warmShellWatchdog() {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		now := time.Now()
		var expired []*warmShell
		m.mu.Lock()
		for k, ws := range m.warmShells {
			ws.mu.Lock()
			idle := now.Sub(ws.lastUsed)
			ws.mu.Unlock()
			if idle >= WarmShellIdleTTL {
				expired = append(expired, ws)
				delete(m.warmShells, k)
			}
		}
		m.mu.Unlock()
		for _, ws := range expired {
			ws.close()
		}
	}
}
