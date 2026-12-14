package server

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/hashicorp/yamux"
	"github.com/lhc44/CloudLatch/internal/proto"
	"github.com/lhc44/CloudLatch/internal/store"
)

func TestEndToEndAgentAndADBApproval(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir + "/state.json")
	if err != nil {
		t.Fatal(err)
	}
	srv := New(st, "proxy", dir, "", 15037, "")
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	dev, err := st.CreateDevice("phone1", "Test Phone")
	if err != nil {
		t.Fatal(err)
	}

	// Start a mock local adbd echo server on the "phone"
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echoLn.Close()
	go func() {
		for {
			c, err := echoLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	// Connect mock cloudlatch-agent over WSS to /ws/agent
	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")
	agentWS, _, err := websocket.DefaultDialer.Dial(wsBase+"/ws/agent", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer agentWS.Close()

	if err := agentWS.WriteJSON(proto.AgentHello{
		DeviceID:   dev.ID,
		Token:      dev.Token,
		TargetAddr: echoLn.Addr().String(),
		Model:      "Pixel-Test",
	}); err != nil {
		t.Fatal(err)
	}
	var ack proto.AgentAck
	if err := agentWS.ReadJSON(&ack); err != nil || !ack.OK {
		t.Fatalf("agent ack failed: %v %+v", err, ack)
	}

	muxCfg := yamux.DefaultConfig()
	muxCfg.EnableKeepAlive = false
	muxCfg.LogOutput = io.Discard
	agentMux, err := yamux.Server(proto.NewWSConn(agentWS), muxCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer agentMux.Close()

	go func() {
		for {
			stream, err := agentMux.Accept()
			if err != nil {
				return
			}
			go func(s net.Conn) {
				defer s.Close()
				local, err := net.Dial("tcp", echoLn.Addr().String())
				if err != nil {
					return
				}
				defer local.Close()
				go io.Copy(local, s)
				_, _ = io.Copy(s, local)
			}(stream)
		}
	}()

	// Wait for hub registration
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !srv.Hub.Status(dev.ID).Online {
		time.Sleep(20 * time.Millisecond)
	}
	if !srv.Hub.Status(dev.ID).Online {
		t.Fatal("device did not register online")
	}

	// External PC connects via /ws/adb -> first attempt must be pending
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	dialADB := func() (*websocket.Conn, proto.ADBAuthResult) {
		ws, _, err := websocket.DefaultDialer.Dial(wsBase+"/ws/adb", nil)
		if err != nil {
			t.Fatal(err)
		}
		_ = ws.WriteJSON(proto.ADBHello{
			DeviceID:  dev.ID,
			PublicKey: base64.StdEncoding.EncodeToString(pub),
			Hostname:  "dev-laptop",
		})
		var chal proto.ADBChallenge
		if err := ws.ReadJSON(&chal); err != nil || chal.Nonce == "" {
			t.Fatalf("challenge failed: %v %+v", err, chal)
		}
		nonce, _ := base64.StdEncoding.DecodeString(chal.Nonce)
		sig := ed25519.Sign(priv, nonce)
		_ = ws.WriteJSON(proto.ADBAuthProof{Signature: base64.StdEncoding.EncodeToString(sig)})
		var res proto.ADBAuthResult
		if err := ws.ReadJSON(&res); err != nil {
			t.Fatalf("auth result failed: %v", err)
		}
		return ws, res
	}

	ws1, res1 := dialADB()
	ws1.Close()
	if res1.Status != "pending" {
		t.Fatalf("expected pending on first connect, got %s", res1.Status)
	}

	// Admin approves visitor
	vis := st.ListVisitors()
	if len(vis) != 1 {
		t.Fatalf("expected 1 visitor, got %d", len(vis))
	}
	if _, err := st.SetVisitorStatus(vis[0].ID, "approved", "permanent"); err != nil {
		t.Fatal(err)
	}

	// Second attempt succeeds and echoes payload end-to-end through WSS -> yamux -> mock adbd!
	ws2, res2 := dialADB()
	defer ws2.Close()
	if res2.Status != "approved" {
		t.Fatalf("expected approved, got %s (%s)", res2.Status, res2.Message)
	}

	payload := []byte("CNXN-hello-cloudlatch")
	if err := ws2.WriteMessage(websocket.BinaryMessage, payload); err != nil {
		t.Fatal(err)
	}
	_, echoed, err := ws2.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if string(echoed) != string(payload) {
		t.Fatalf("expected %q, got %q", payload, echoed)
	}
	_ = ws2.Close()
	srv.Hub.Disconnect(dev.ID)
	time.Sleep(40 * time.Millisecond)
}

func TestSettingsSerialization(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir + "/state.json")
	if err != nil {
		t.Fatal(err)
	}
	_ = st.UpdateSettings(func(s *store.Settings) {
		s.ADBIdleTimeoutSec = 90
		s.WebBgCutoffSec = 20
	})
	raw, _ := json.Marshal(st.Settings())
	if !strings.Contains(string(raw), `"adb_idle_timeout_sec":90`) {
		t.Fatalf("unexpected settings JSON: %s", raw)
	}
}
