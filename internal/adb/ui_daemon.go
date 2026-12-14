package adb

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	UIDaemonIdleTTL = 10 * time.Minute
	uiDaemonRemote  = "/data/local/tmp/cloudlatch-ui.jar"
	uiReadyMarker   = "__CL_UI_READY__"
	uiEndMarker     = "__CL_UI_END__"
)

type uiDaemon struct {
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

func (m *Manager) uiJarPath() string {
	return filepath.Join(filepath.Dir(m.KeyPath), "cloudlatch-ui.jar")
}

func (m *Manager) UIJarAvailable() bool {
	st, err := os.Stat(m.uiJarPath())
	return err == nil && !st.IsDir() && st.Size() > 100
}

func (m *Manager) ensureUIJarPushed(serial string) error {
	jarPath := m.uiJarPath()
	raw, err := os.ReadFile(jarPath)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(raw)
	want := hex.EncodeToString(sum[:])

	checkCmd := fmt.Sprintf(`[ -f %s ] && [ "$(toybox sha256sum %s 2>/dev/null | cut -d ' ' -f 1)" = %s ] && printf hit || printf miss`,
		uiDaemonRemote, uiDaemonRemote, want)
	if out, err := m.runADB(8*time.Second, serial, "shell", checkCmd); err == nil && strings.TrimSpace(out) == "hit" {
		return nil
	}
	if _, err := m.runADB(15*time.Second, serial, "push", jarPath, uiDaemonRemote); err != nil {
		return err
	}
	_, _ = m.runADB(5*time.Second, serial, "shell", "chmod 0444 "+uiDaemonRemote)
	return nil
}

func (m *Manager) startUIDaemon(deviceID, serial string) (*uiDaemon, error) {
	if err := m.ensureUIJarPushed(serial); err != nil {
		return nil, err
	}
	base := m.BaseArgs(serial)
	full := append(base[1:], "shell", "CLASSPATH="+uiDaemonRemote, "app_process", "/", "io.cloudlatch.UiDaemon")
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
	cmd.Stderr = io.Discard

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, err
	}

	reader := bufio.NewReaderSize(stdout, 128*1024)
	readyCh := make(chan error, 1)
	go func() {
		for {
			line, rerr := reader.ReadString('\n')
			if rerr != nil {
				readyCh <- rerr
				return
			}
			if strings.TrimSpace(line) == uiReadyMarker {
				readyCh <- nil
				return
			}
		}
	}()

	select {
	case err := <-readyCh:
		if err != nil {
			_ = stdin.Close()
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			_ = cmd.Wait()
			return nil, fmt.Errorf("UiDaemon startup failed: %w", err)
		}
	case <-time.After(6 * time.Second):
		_ = stdin.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
		return nil, errors.New("UiDaemon startup timeout")
	}

	now := time.Now()
	return &uiDaemon{
		deviceID: deviceID,
		serial:   serial,
		cmd:      cmd,
		stdin:    stdin,
		reader:   reader,
		started:  now,
		lastUsed: now,
	}, nil
}

func (d *uiDaemon) close() {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	d.closed = true
	d.mu.Unlock()

	_, _ = io.WriteString(d.stdin, "QUIT\n")
	_ = d.stdin.Close()
	if d.cmd != nil && d.cmd.Process != nil {
		done := make(chan struct{})
		go func() {
			_ = d.cmd.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(400 * time.Millisecond):
			_ = d.cmd.Process.Kill()
			<-done
		}
	}
}

func (d *uiDaemon) dump(timeout time.Duration, limit int) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return "", errors.New("ui daemon closed")
	}
	if _, err := io.WriteString(d.stdin, fmt.Sprintf("DUMP %d\n", limit)); err != nil {
		return "", err
	}

	type res struct {
		json string
		err  error
	}
	ch := make(chan res, 1)
	go func() {
		var sb strings.Builder
		for {
			line, err := d.reader.ReadString('\n')
			if err != nil {
				ch <- res{err: err}
				return
			}
			if strings.TrimSpace(line) == uiEndMarker {
				ch <- res{json: strings.TrimSpace(sb.String())}
				return
			}
			sb.WriteString(line)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	select {
	case <-ctx.Done():
		return "", errors.New("UiDaemon dump timeout")
	case r := <-ch:
		if r.err != nil {
			return "", r.err
		}
		d.lastUsed = time.Now()
		return r.json, nil
	}
}

// DumpUITreeFast returns a compact JSON array of visible/clickable UI nodes using the
// 10-minute auto-renewing UiDaemon (~50ms warm). Returns an error if cloudlatch-ui.jar
// is unavailable or fails so callers can fall back to uiautomator dump.
func (m *Manager) DumpUITreeFast(deviceID string, limit int) (string, error) {
	if !m.UIJarAvailable() {
		return "", errors.New("cloudlatch-ui.jar not installed")
	}
	serial, err := m.EnsureConnected(deviceID)
	if err != nil {
		return "", err
	}
	d, err := m.getOrCreateUIDaemon(deviceID, serial)
	if err != nil {
		return "", err
	}
	out, err := d.dump(5*time.Second, limit)
	if err != nil {
		m.CloseUIDaemon(deviceID)
		return "", err
	}
	return out, nil
}

func (m *Manager) getOrCreateUIDaemon(deviceID, serial string) (*uiDaemon, error) {
	m.mu.Lock()
	d := m.uiDaemons[deviceID]
	if d != nil && d.serial == serial {
		m.mu.Unlock()
		return d, nil
	}
	if d != nil {
		delete(m.uiDaemons, deviceID)
	}
	m.mu.Unlock()

	if d != nil {
		d.close()
	}
	fresh, err := m.startUIDaemon(deviceID, serial)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	if prev := m.uiDaemons[deviceID]; prev != nil {
		delete(m.uiDaemons, deviceID)
		go prev.close()
	}
	m.uiDaemons[deviceID] = fresh
	m.mu.Unlock()
	return fresh, nil
}

func (m *Manager) CloseUIDaemon(deviceID string) {
	m.mu.Lock()
	d := m.uiDaemons[deviceID]
	if d != nil {
		delete(m.uiDaemons, deviceID)
	}
	m.mu.Unlock()
	if d != nil {
		d.close()
	}
}

func (m *Manager) CloseAllUIDaemons() {
	m.mu.Lock()
	list := make([]*uiDaemon, 0, len(m.uiDaemons))
	for k, d := range m.uiDaemons {
		list = append(list, d)
		delete(m.uiDaemons, k)
	}
	m.mu.Unlock()
	for _, d := range list {
		d.close()
	}
}

func (m *Manager) CloseAllWarmWorkers() {
	m.CloseAllWarmShells()
	m.CloseAllUIDaemons()
}

func (m *Manager) uiDaemonWatchdog() {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		now := time.Now()
		var expired []*uiDaemon
		m.mu.Lock()
		for k, d := range m.uiDaemons {
			d.mu.Lock()
			idle := now.Sub(d.lastUsed)
			d.mu.Unlock()
			if idle >= UIDaemonIdleTTL {
				expired = append(expired, d)
				delete(m.uiDaemons, k)
			}
		}
		m.mu.Unlock()
		for _, d := range expired {
			d.close()
		}
	}
}
