package scrcpy

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	Version       = "4.0"
	ServerSHA256  = "84924bd564a1eb6089c872c7521f968058977f91f5ff02514a8c74aff3210f3a"
	ClipboardMax  = 6000
	MicBitrate    = 64000
	remoteCache   = "/data/local/tmp/cloudlatch-scrcpy-cache-" + Version + "-" + ServerSHA256 + ".jar"
)

type VideoProfile struct {
	MaxSize int
	FPS     int
	Bitrate int
}

func SelectVideoProfile(profile string, customKbps int) (VideoProfile, error) {
	switch profile {
	case "", "balanced":
		return VideoProfile{MaxSize: 960, FPS: 24, Bitrate: 1200000}, nil
	case "low":
		return VideoProfile{MaxSize: 720, FPS: 20, Bitrate: 600000}, nil
	case "high":
		return VideoProfile{MaxSize: 1280, FPS: 30, Bitrate: 2400000}, nil
	case "custom":
		if customKbps < 10 || customKbps > 600 {
			return VideoProfile{}, errors.New("自定义码率须在 10 到 600 kbps 之间")
		}
		switch {
		case customKbps <= 30:
			return VideoProfile{MaxSize: 256, FPS: 2, Bitrate: customKbps * 1000}, nil
		case customKbps <= 60:
			return VideoProfile{MaxSize: 352, FPS: 5, Bitrate: customKbps * 1000}, nil
		case customKbps < 100:
			return VideoProfile{MaxSize: 416, FPS: 8, Bitrate: customKbps * 1000}, nil
		case customKbps <= 200:
			return VideoProfile{MaxSize: 480, FPS: 12, Bitrate: customKbps * 1000}, nil
		case customKbps <= 350:
			return VideoProfile{MaxSize: 576, FPS: 15, Bitrate: customKbps * 1000}, nil
		default:
			return VideoProfile{MaxSize: 720, FPS: 20, Bitrate: customKbps * 1000}, nil
		}
	default:
		return VideoProfile{}, errors.New("不支持的视频码率档位")
	}
}

func VerifyServerJar(path string) bool {
	if path == "" {
		return false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]) == ServerSHA256
}

type Session struct {
	adbBase []string
	adbEnv  []string
	jarPath string
	scid    string
	remote  string
	port    int
	cmd     *exec.Cmd
	cmdDone chan error

	Video   net.Conn
	Audio   net.Conn
	Control net.Conn

	ctrlMu sync.Mutex
	closed chan struct{}
	once   sync.Once
}

func randomSCID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	b[0] &= 0x7f
	return hex.EncodeToString(b[:])
}

func NewSession(adbBase, adbEnv []string, jarPath string) *Session {
	scid := randomSCID()
	return &Session{
		adbBase: adbBase,
		adbEnv:  adbEnv,
		jarPath: jarPath,
		scid:    scid,
		remote:  fmt.Sprintf("/data/local/tmp/cloudlatch-scrcpy-%s.jar", scid),
		closed:  make(chan struct{}),
	}
}

func (s *Session) runADB(timeout time.Duration, args ...string) ([]byte, error) {
	fullArgs := append(append([]string{}, s.adbBase[1:]...), args...)
	cmd := exec.Command(s.adbBase[0], fullArgs...)
	cmd.Env = s.adbEnv
	done := make(chan struct{})
	var out []byte
	var err error
	go func() {
		out, err = cmd.Output()
		close(done)
	}()
	select {
	case <-done:
		return out, err
	case <-time.After(timeout):
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		return nil, errors.New("ADB 命令超时")
	}
}

func (s *Session) prepareRemote() error {
	remoteOK := fmt.Sprintf(`[ -f %s ] && [ ! -L %s ] && [ "$(toybox sha256sum %s 2>/dev/null | cut -d ' ' -f 1)" = %s ]`,
		remoteCache, remoteCache, remoteCache, ServerSHA256)
	hitCmd := fmt.Sprintf(`if %s && cp %s %s && chmod 0444 %s; then printf hit; else printf miss; fi`,
		remoteOK, remoteCache, s.remote, s.remote)
	out, err := s.runADB(12*time.Second, "shell", hitCmd)
	if err == nil && strings.TrimSpace(string(out)) == "hit" {
		return nil
	}
	if _, err := s.runADB(25*time.Second, "push", s.jarPath, s.remote); err != nil {
		return fmt.Errorf("推送 scrcpy 组件到手机失败: %w", err)
	}
	cacheCmd := fmt.Sprintf(`chmod 0444 %s && cp %s %s.tmp && chmod 0444 %s.tmp && mv -f %s.tmp %s`,
		s.remote, s.remote, remoteCache, remoteCache, remoteCache, remoteCache)
	_, _ = s.runADB(10*time.Second, "shell", cacheCmd)
	return nil
}

func (s *Session) startServer(serverArgs []string, withControl bool, isAudio bool) error {
	if err := s.prepareRemote(); err != nil {
		return err
	}
	out, err := s.runADB(8*time.Second, "forward", "--no-rebind", "tcp:0", "localabstract:scrcpy_"+s.scid)
	if err != nil {
		return fmt.Errorf("建立 ADB 端口转发失败: %w", err)
	}
	port, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || port < 1024 || port > 65535 {
		return errors.New("ADB 未返回有效转发端口")
	}
	s.port = port

	shellArgs := []string{
		"shell",
		"CLASSPATH=" + s.remote,
		"app_process", "/", "com.genymobile.scrcpy.Server", Version,
		"scid=" + s.scid,
		"tunnel_forward=true",
	}
	shellArgs = append(shellArgs, serverArgs...)
	fullArgs := append(append([]string{}, s.adbBase[1:]...), shellArgs...)
	s.cmd = exec.Command(s.adbBase[0], fullArgs...)
	s.cmd.Env = s.adbEnv
	var stderrBuf bytes.Buffer
	s.cmd.Stderr = &stderrBuf
	if err := s.cmd.Start(); err != nil {
		return fmt.Errorf("启动手机端 scrcpy 失败: %w", err)
	}
	s.cmdDone = make(chan error, 1)
	go func() {
		s.cmdDone <- s.cmd.Wait()
	}()

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-s.closed:
			return errors.New("会话已停止")
		case exitErr := <-s.cmdDone:
			msg := strings.TrimSpace(stderrBuf.String())
			if len(msg) > 220 {
				msg = msg[:220]
			}
			if msg != "" {
				return fmt.Errorf("手机端 scrcpy 退出: %s", msg)
			}
			return fmt.Errorf("手机端 scrcpy 异常退出 (%v)", exitErr)
		default:
		}
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", s.port), 1500*time.Millisecond)
		if err != nil {
			time.Sleep(150 * time.Millisecond)
			continue
		}
		var dummy [1]byte
		_ = conn.SetReadDeadline(time.Now().Add(2500 * time.Millisecond))
		_, err = io.ReadFull(conn, dummy[:])
		if err != nil || dummy[0] != 0 {
			_ = conn.Close()
			time.Sleep(150 * time.Millisecond)
			continue
		}
		_ = conn.SetReadDeadline(time.Time{})
		if isAudio {
			s.Audio = conn
		} else {
			s.Video = conn
		}
		if withControl {
			ctrl, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", s.port), 5*time.Second)
			if err != nil {
				_ = conn.Close()
				s.Video = nil
				return errors.New("scrcpy 控制通道未就绪")
			}
			s.Control = ctrl
		}
		return nil
	}
	return errors.New("等待手机端 scrcpy 响应超时")
}

func (s *Session) StartScreen(prof VideoProfile) error {
	return s.startServer([]string{
		"video_source=display",
		"video_codec=h264",
		"send_device_meta=false",
		"send_frame_meta=true",
		"send_stream_meta=true",
		"send_dummy_byte=true",
		"audio=false",
		"control=true",
		"clipboard_autosync=false",
		fmt.Sprintf("max_size=%d", prof.MaxSize),
		fmt.Sprintf("max_fps=%d", prof.FPS),
		fmt.Sprintf("video_bit_rate=%d", prof.Bitrate),
		"video_codec_options=i-frame-interval=2",
		"log_level=error",
	}, true, false)
}

func (s *Session) StartCamera(facing string, prof VideoProfile) error {
	if facing != "front" {
		facing = "back"
	}
	camSize := prof.MaxSize
	if camSize < 720 {
		camSize = 720
	}
	return s.startServer([]string{
		"video_source=camera",
		"camera_facing=" + facing,
		"video_codec=h264",
		"send_device_meta=false",
		"send_frame_meta=true",
		"send_stream_meta=true",
		"send_dummy_byte=true",
		"audio=false",
		"control=false",
		fmt.Sprintf("max_size=%d", camSize),
		fmt.Sprintf("video_bit_rate=%d", prof.Bitrate),
		"video_codec_options=i-frame-interval=2",
		"log_level=error",
	}, false, false)
}

func (s *Session) StartMic() error {
	return s.startServer([]string{
		"video=false",
		"audio=true",
		"audio_source=mic",
		"audio_codec=aac",
		fmt.Sprintf("audio_bit_rate=%d", MicBitrate),
		"control=false",
		"send_device_meta=false",
		"send_frame_meta=true",
		"send_stream_meta=true",
		"send_dummy_byte=true",
		"log_level=error",
	}, false, true)
}

func touchPacket(action byte, x, y, width, height uint32) []byte {
	b := make([]byte, 32)
	b[0] = 2 // TYPE_INJECT_TOUCH_EVENT
	b[1] = action
	// pointerId uint64 = 0 (bytes 2..9)
	binary.BigEndian.PutUint32(b[10:14], x)
	binary.BigEndian.PutUint32(b[14:18], y)
	binary.BigEndian.PutUint16(b[18:20], uint16(width))
	binary.BigEndian.PutUint16(b[20:22], uint16(height))
	if action != 1 {
		binary.BigEndian.PutUint16(b[22:24], 65535)
	}
	return b
}

func (s *Session) Tap(x, y, w, h uint32) error {
	s.ctrlMu.Lock()
	defer s.ctrlMu.Unlock()
	if s.Control == nil {
		return errors.New("控制通道未就绪")
	}
	if _, err := s.Control.Write(touchPacket(0, x, y, w, h)); err != nil {
		return err
	}
	time.Sleep(25 * time.Millisecond)
	_, err := s.Control.Write(touchPacket(1, x, y, w, h))
	return err
}

func (s *Session) Swipe(x1, y1, x2, y2, w, h, durMs uint32) error {
	s.ctrlMu.Lock()
	defer s.ctrlMu.Unlock()
	if s.Control == nil {
		return errors.New("控制通道未就绪")
	}
	if durMs < 80 {
		durMs = 80
	}
	if durMs > 600 {
		durMs = 600
	}
	steps := int(durMs / 32)
	if steps < 4 {
		steps = 4
	}
	if steps > 12 {
		steps = 12
	}
	if _, err := s.Control.Write(touchPacket(0, x1, y1, w, h)); err != nil {
		return err
	}
	stepDur := time.Duration(durMs/uint32(steps)) * time.Millisecond
	lx, ly := x1, y1
	for i := 1; i <= steps; i++ {
		time.Sleep(stepDur)
		nx := uint32(int64(x1) + (int64(x2)-int64(x1))*int64(i)/int64(steps))
		ny := uint32(int64(y1) + (int64(y2)-int64(y1))*int64(i)/int64(steps))
		if _, err := s.Control.Write(touchPacket(2, nx, ny, w, h)); err != nil {
			_, _ = s.Control.Write(touchPacket(1, lx, ly, w, h))
			return err
		}
		lx, ly = nx, ny
	}
	_, err := s.Control.Write(touchPacket(1, lx, ly, w, h))
	return err
}

func (s *Session) ReadClipboard() (string, error) {
	s.ctrlMu.Lock()
	defer s.ctrlMu.Unlock()
	if s.Control == nil {
		return "", errors.New("控制通道未就绪")
	}
	if _, err := s.Control.Write([]byte{0x08, 0x00}); err != nil {
		return "", err
	}
	_ = s.Control.SetReadDeadline(time.Now().Add(1500 * time.Millisecond))
	defer s.Control.SetReadDeadline(time.Time{})
	var hdr [5]byte
	if _, err := io.ReadFull(s.Control, hdr[:]); err != nil {
		return "", nil
	}
	if hdr[0] != 0 {
		return "", errors.New("手机未返回剪贴板内容")
	}
	length := binary.BigEndian.Uint32(hdr[1:5])
	if length > ClipboardMax {
		return "", errors.New("剪贴板文字超过 6000 字节")
	}
	buf := make([]byte, length)
	if _, err := io.ReadFull(s.Control, buf); err != nil {
		return "", err
	}
	return string(buf), nil
}

func (s *Session) WriteClipboard(text string) error {
	s.ctrlMu.Lock()
	defer s.ctrlMu.Unlock()
	if s.Control == nil {
		return errors.New("控制通道未就绪")
	}
	raw := []byte(text)
	if len(raw) == 0 || len(raw) > ClipboardMax {
		return errors.New("请输入 1-6000 字节文字")
	}
	pkt := make([]byte, 14+len(raw))
	pkt[0] = 9 // TYPE_SET_CLIPBOARD
	// sequence uint64 = 0 (bytes 1..8)
	pkt[9] = 1 // paste = true
	binary.BigEndian.PutUint32(pkt[10:14], uint32(len(raw)))
	copy(pkt[14:], raw)
	_, err := s.Control.Write(pkt)
	return err
}

func (s *Session) Close() {
	s.once.Do(func() {
		close(s.closed)
		for _, c := range []net.Conn{s.Video, s.Audio, s.Control} {
			if c != nil {
				_ = c.Close()
			}
		}
		if s.cmd != nil && s.cmd.Process != nil {
			_ = s.cmd.Process.Kill()
			if s.cmdDone != nil {
				select {
				case <-s.cmdDone:
				case <-time.After(500 * time.Millisecond):
				}
			}
		}
		if s.port > 0 {
			_, _ = s.runADB(3*time.Second, "forward", "--remove", fmt.Sprintf("tcp:%d", s.port))
		}
		_, _ = s.runADB(3*time.Second, "shell", "rm", "-f", s.remote)
	})
}
