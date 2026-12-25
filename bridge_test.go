package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func makeTestJWT(exp int64) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	pay, _ := json.Marshal(map[string]any{"exp": exp, "uid": 100001, "zone": "CN"})
	return hdr + "." + base64.RawURLEncoding.EncodeToString(pay) + ".sig"
}

func TestConfigPlainPasswordAndAuthOnlyLoad(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	raw := `{
		"jiachao": {
			"phone": "13800000000",
			"password": "secret-password"
		}
	}`
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	// Full LoadConfig should fail without bemfa / device_id
	if _, err := LoadConfig(cfgPath); err == nil {
		t.Fatalf("expected LoadConfig to fail when bemfa/device_id are missing")
	}

	// LoadConfigForAuth should succeed and compute lowercase MD5
	cfg, err := LoadConfigForAuth(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfigForAuth failed: %v", err)
	}
	wantMD5 := md5LowerHex("secret-password")
	if cfg.Jiachao.PasswordMD5 != wantMD5 {
		t.Fatalf("PasswordMD5 = %q, want %q", cfg.Jiachao.PasswordMD5, wantMD5)
	}
}

func TestListDevicesAndAuthRetry(t *testing.T) {
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "token.json")
	freshExp := time.Now().Add(45 * 24 * time.Hour).Unix()
	oldTok := makeTestJWT(time.Now().Add(10 * 24 * time.Hour).Unix())
	newTok := makeTestJWT(freshExp)
	_ = os.WriteFile(tokenPath, []byte(`{"token":"`+oldTok+`","expireAt":`+strconv.FormatInt(time.Now().Add(10*24*time.Hour).Unix(), 10)+`}`), 0o600)

	var loginCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/user/device/list":
			if r.Header.Get("token") == oldTok {
				w.WriteHeader(465)
				_, _ = w.Write([]byte(`{"msg":"Token Invalid"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"list": []map[string]any{
					{
						"devIdInt":   123456,
						"ID":         "00002500000000000001",
						"product_id": "25",
						"dtype":      "LT",
						"alias":      "卧室睡眠灯",
						"roomName":   "卧室",
						"userAuth":   "owner",
					},
				},
			})
		case "/v2/user/login":
			loginCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":    newTok,
				"expireAt": freshExp,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	logger, _ := NewLogger("", 1, 1, nil)
	cfg := defaultConfig().Jiachao
	cfg.BaseURL = srv.URL
	cfg.Phone = "13800000000"
	cfg.PasswordMD5 = "deadbeef"
	cli := NewJiachaoClient(cfg, tokenPath, logger)

	devs, err := cli.ListDevices(context.Background())
	if err != nil {
		t.Fatalf("ListDevices failed: %v", err)
	}
	if loginCalls.Load() != 1 || len(devs) != 1 || devs[0].DevIDInt.String() != "123456" || devs[0].DType != "LT" || devs[0].Alias != "卧室睡眠灯" {
		t.Fatalf("unexpected devices result: %+v, logins=%d", devs, loginCalls.Load())
	}
}

func TestMQTTRemainingLengthCodec(t *testing.T) {
	cases := []int{0, 1, 127, 128, 16383, 16384, 2097151, 2097152, 268435455}
	for _, n := range cases {
		enc, err := encodeRemainingLength(n)
		if err != nil {
			t.Fatalf("encode %d failed: %v", n, err)
		}
		dec, err := decodeRemainingLength(bufio.NewReader(bytes.NewReader(enc)))
		if err != nil {
			t.Fatalf("decode %d failed: %v", n, err)
		}
		if dec != n {
			t.Fatalf("mismatch: got %d want %d", dec, n)
		}
	}
}

func TestJWTExpFallbackAndProactiveRefresh(t *testing.T) {
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "token.json")
	var loginCalls atomic.Int32

	freshExp := time.Now().Add(45 * 24 * time.Hour).Unix()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/user/login" {
			loginCalls.Add(1)
			if r.URL.Query().Get("countryCode") != "+86" {
				t.Errorf("countryCode = %q, want +86", r.URL.Query().Get("countryCode"))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":    makeTestJWT(freshExp),
				"expireAt": freshExp,
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	// Write token.json WITHOUT expireAt, only JWT exp (valid for 10 days)
	validJWT := makeTestJWT(time.Now().Add(10 * 24 * time.Hour).Unix())
	_ = os.WriteFile(tokenPath, []byte(`{"token":"`+validJWT+`"}`), 0o600)

	logger, _ := NewLogger("", 1, 1, nil)
	cfg := defaultConfig().Jiachao
	cfg.BaseURL = srv.URL
	cfg.Phone = "13800000000"
	cfg.PasswordMD5 = "deadbeef"
	cfg.DeviceID = "123456"
	cli := NewJiachaoClient(cfg, tokenPath, logger)

	tc, refreshed, err := cli.GetToken(context.Background(), false)
	if err != nil {
		t.Fatalf("GetToken failed: %v", err)
	}
	if refreshed || loginCalls.Load() != 0 || tc.Token != validJWT {
		t.Fatalf("expected valid JWT reuse, got refreshed=%v logins=%d", refreshed, loginCalls.Load())
	}

	// Now write a token expiring in 12 hours (< 24h threshold) -> must proactively login
	expiringJWT := makeTestJWT(time.Now().Add(12 * time.Hour).Unix())
	time.Sleep(20 * time.Millisecond)
	_ = os.WriteFile(tokenPath, []byte(`{"token":"`+expiringJWT+`"}`), 0o600)

	tc2, refreshed2, err := cli.GetToken(context.Background(), false)
	if err != nil {
		t.Fatalf("proactive GetToken failed: %v", err)
	}
	if !refreshed2 || loginCalls.Load() != 1 || tc2.ExpireAt != freshExp {
		t.Fatalf("expected proactive login, got refreshed=%v logins=%d exp=%d", refreshed2, loginCalls.Load(), tc2.ExpireAt)
	}
}

func TestHealthCheckDetectsRevokedTokenAndRefreshes(t *testing.T) {
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "token.json")
	freshExp := time.Now().Add(45 * 24 * time.Hour).Unix()
	oldTok := makeTestJWT(time.Now().Add(10 * 24 * time.Hour).Unix())
	newTok := makeTestJWT(freshExp)
	_ = os.WriteFile(tokenPath, []byte(`{"token":"`+oldTok+`","expireAt":`+strconv.FormatInt(time.Now().Add(10*24*time.Hour).Unix(), 10)+`}`), 0o600)

	var loginCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/user/device/deviceInfo":
			if r.Header.Get("token") == oldTok {
				w.WriteHeader(465)
				_, _ = w.Write([]byte(`{"msg":"Token Invalid"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"devIdInt": 123456,
				"alias":    "卧室睡眠灯",
			})
		case "/v2/user/login":
			loginCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":    newTok,
				"expireAt": freshExp,
			})
		}
	}))
	defer srv.Close()

	logger, _ := NewLogger("", 1, 1, nil)
	cfg := defaultConfig().Jiachao
	cfg.BaseURL = srv.URL
	cfg.Phone = "13800000000"
	cfg.PasswordMD5 = "deadbeef"
	cfg.DeviceID = "123456"
	cli := NewJiachaoClient(cfg, tokenPath, logger)

	res, err := cli.HealthCheck(context.Background())
	if err != nil {
		t.Fatalf("HealthCheck failed: %v", err)
	}
	if !res.TokenRefreshed || loginCalls.Load() != 1 || res.DeviceAlias != "卧室睡眠灯" {
		t.Fatalf("unexpected health result: %+v, logins=%d", res, loginCalls.Load())
	}
}

func TestExecRetriesTransient5xx(t *testing.T) {
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "token.json")
	exp := time.Now().Add(10 * 24 * time.Hour).Unix()
	_ = os.WriteFile(tokenPath, []byte(`{"token":"`+makeTestJWT(exp)+`","expireAt":`+strconv.FormatInt(exp, 10)+`}`), 0o600)

	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path != "/v2/smart/device/exec" {
			http.Error(w, "bad", 404)
			return
		}
		n := attempts.Add(1)
		if n == 1 {
			w.WriteHeader(502)
			_, _ = w.Write([]byte("bad gateway"))
			return
		}
		_, _ = w.Write([]byte(`{"deviceIds":"123456","result":"success"}`))
	}))
	defer srv.Close()

	logger, _ := NewLogger("", 1, 1, nil)
	cfg := defaultConfig().Jiachao
	cfg.BaseURL = srv.URL
	cfg.Phone = "13800000000"
	cfg.PasswordMD5 = "abc"
	cfg.DeviceID = "123456"
	cfg.MaxRetries = 2
	cli := NewJiachaoClient(cfg, tokenPath, logger)

	res, err := cli.TurnOn(context.Background())
	if err != nil || !res.Success || attempts.Load() != 2 {
		t.Fatalf("expected success on 2nd attempt: res=%+v err=%v attempts=%d", res, err, attempts.Load())
	}
}

func TestLoggerRotation(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "bridge.log")
	logger, err := NewLogger(logPath, 1, 2, nil)
	if err != nil {
		t.Fatalf("NewLogger: %v", err)
	}
	logger.maxBytes = 200 // tiny threshold to trigger rotation
	for i := 0; i < 15; i++ {
		logger.Info("测试日志行 number=%d padding=abcdefghijklmnopqrstuvwxyz", i)
	}
	_ = logger.Close()

	for _, name := range []string{"bridge.log", "bridge.log.1", "bridge.log.2"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("expected rotated log %s to exist: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "bridge.log.3")); err == nil {
		t.Fatalf("bridge.log.3 should not exist when maxBackups=2")
	}
}

func TestFeishuAlerterCooldownAndSign(t *testing.T) {
	var received atomic.Int32
	var lastSign string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		mu.Lock()
		if s, ok := m["sign"].(string); ok {
			lastSign = s
		}
		mu.Unlock()
		received.Add(1)
		w.WriteHeader(200)
	}))
	defer srv.Close()

	logger, _ := NewLogger("", 1, 1, nil)
	alerter := NewAlerter(AlertConfig{
		FeishuWebhook: srv.URL,
		FeishuSecret:  "test-secret",
		CooldownSec:   3600,
	}, logger)

	alerter.Notify(context.Background(), "k1", "标题1", "详情1", false)
	alerter.Notify(context.Background(), "k1", "标题2", "详情2", false) // suppressed by cooldown
	alerter.Notify(context.Background(), "k1", "恢复", "详情3", true)   // bypasses cooldown

	if received.Load() != 2 {
		t.Fatalf("expected 2 alerts (1 + 1 bypass), got %d", received.Load())
	}
	mu.Lock()
	if lastSign == "" {
		t.Fatalf("expected non-empty HMAC sign")
	}
	mu.Unlock()
}

// --- In-process TLS MQTT mock broker for end-to-end Bridge testing ---

type mockMQTTBroker struct {
	ln       net.Listener
	certPool *x509.CertPool
	host     string
	port     int

	mu          sync.Mutex
	conns       []net.Conn
	connectCnt  int
	published   []MQTTMessage
	pubAckCount int
	echoSet     bool
	connReady   chan net.Conn
}

func startMockTLSBroker(t *testing.T, echoSet bool) *mockMQTTBroker {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)

	tlsCert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{tlsCert}})
	if err != nil {
		t.Fatal(err)
	}
	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)

	b := &mockMQTTBroker{
		ln:        ln,
		certPool:  pool,
		host:      host,
		port:      port,
		echoSet:   echoSet,
		connReady: make(chan net.Conn, 10),
	}
	go b.acceptLoop()
	t.Cleanup(func() {
		_ = ln.Close()
		b.mu.Lock()
		for _, c := range b.conns {
			_ = c.Close()
		}
		b.mu.Unlock()
	})
	return b
}

func (m *mockMQTTBroker) acceptLoop() {
	for {
		c, err := m.ln.Accept()
		if err != nil {
			return
		}
		m.mu.Lock()
		m.conns = append(m.conns, c)
		m.connectCnt++
		m.mu.Unlock()
		go m.serveConn(c)
	}
}

func (m *mockMQTTBroker) serveConn(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	readySent := false
	for {
		pktType, flags, payload, err := readMQTTPacket(br)
		if err != nil {
			return
		}
		switch pktType {
		case mqttPktConnect:
			_, _ = c.Write([]byte{mqttPktConnAck << 4, 0x02, 0x00, 0x00})
		case mqttPktSubscribe:
			pktID := binary.BigEndian.Uint16(payload[:2])
			pos := 2
			count := 0
			for pos < len(payload) {
				tlen := int(binary.BigEndian.Uint16(payload[pos : pos+2]))
				pos += 2 + tlen + 1
				count++
			}
			resp := make([]byte, 0, 4+count)
			resp = append(resp, mqttPktSubAck<<4, byte(2+count), byte(pktID>>8), byte(pktID))
			for i := 0; i < count; i++ {
				resp = append(resp, 0x00)
			}
			_, _ = c.Write(resp)
			if !readySent {
				readySent = true
				m.connReady <- c
			}
		case mqttPktPublish:
			msg, _, err := decodePublish(flags, payload)
			if err == nil {
				m.mu.Lock()
				m.published = append(m.published, msg)
				m.mu.Unlock()
				if m.echoSet {
					// Simulate Bemfa echoing /set publish back to subscribed client
					echoPkt, _ := encodePublishQoS0(msg.Topic, msg.Payload)
					_, _ = c.Write(echoPkt)
				}
			}
		case mqttPktPubAck:
			m.mu.Lock()
			m.pubAckCount++
			m.mu.Unlock()
		case mqttPktPingReq:
			_, _ = c.Write([]byte{mqttPktPingResp << 4, 0x00})
		case mqttPktDisconnect:
			return
		}
	}
}

func (m *mockMQTTBroker) pushToClient(c net.Conn, topic, payload string, qos byte) error {
	var body bytes.Buffer
	writeMQTTString(&body, topic)
	hdr := byte(mqttPktPublish << 4)
	if qos == 1 {
		hdr |= 0x02
		body.WriteByte(0x00)
		body.WriteByte(0x07)
	}
	body.WriteString(payload)
	pkt, err := framePacket(hdr, body.Bytes())
	if err != nil {
		return err
	}
	_, err = c.Write(pkt)
	return err
}

func TestBridgeReconnectNoEchoLoopAndOnHashSingleExec(t *testing.T) {
	broker := startMockTLSBroker(t, true) // echo /set back to client

	var execMu sync.Mutex
	var execSIDs []int
	var slowHTTP atomic.Bool

	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "token.json")
	exp := time.Now().Add(10 * 24 * time.Hour).Unix()
	_ = os.WriteFile(tokenPath, []byte(`{"token":"`+makeTestJWT(exp)+`","expireAt":`+strconv.FormatInt(exp, 10)+`}`), 0o600)

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/smart/device/exec" {
			var req struct {
				SID int `json:"sid"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if slowHTTP.Load() {
				// Exceeds 2s dedup window to test echo-loop immunity
				time.Sleep(2200 * time.Millisecond)
			}
			execMu.Lock()
			execSIDs = append(execSIDs, req.SID)
			execMu.Unlock()
			_, _ = w.Write([]byte(`{"deviceIds":"123456","result":"success"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer apiSrv.Close()

	cfg := defaultConfig()
	cfg.Bemfa.Host = broker.host
	cfg.Bemfa.Port = broker.port
	cfg.Bemfa.UID = "testuid123456"
	cfg.Bemfa.Topic = "lamp002"
	cfg.Bemfa.SubscribeSetTopic = true
	cfg.Bemfa.KeepAliveSec = 20
	cfg.Jiachao.BaseURL = apiSrv.URL
	cfg.Jiachao.Phone = "13800000000"
	cfg.Jiachao.PasswordMD5 = "abc"
	cfg.Jiachao.DeviceID = "123456"
	cfg.HealthCheck.Enabled = false

	logger, _ := NewLogger(filepath.Join(dir, "bridge.log"), 1, 2, nil)
	defer logger.Close()
	cli := NewJiachaoClient(cfg.Jiachao, tokenPath, logger)
	bridge := NewBridge(&cfg, cli, logger, NewAlerter(cfg.Alert, logger))
	bridge.tlsConfig = &tls.Config{RootCAs: broker.certPool, ServerName: "127.0.0.1"}
	bridge.minBackoff = 100 * time.Millisecond
	bridge.maxBackoff = 200 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		bridge.Run(ctx)
	}()

	// Wait for first connection
	var conn1 net.Conn
	select {
	case conn1 = <-broker.connReady:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for first MQTT connection")
	}

	// 1. Test on#50#ffffff with QoS 1 + broker echoing "on" on /set -> must execute ONCE
	if err := broker.pushToClient(conn1, "lamp002", "on#50#ffffff", 1); err != nil {
		t.Fatal(err)
	}
	time.Sleep(400 * time.Millisecond)

	execMu.Lock()
	if len(execSIDs) != 1 || execSIDs[0] != 11 {
		t.Fatalf("on#50#ffffff expected single exec [11], got %v", execSIDs)
	}
	execMu.Unlock()

	broker.mu.Lock()
	if broker.pubAckCount != 1 {
		t.Fatalf("expected 1 PUBACK for QoS 1 message, got %d", broker.pubAckCount)
	}
	broker.mu.Unlock()

	// 2. Test slow HTTP (>2.2s) + /set echo -> must NOT trigger echo loop
	slowHTTP.Store(true)
	if err := broker.pushToClient(conn1, "lamp002", "off", 0); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2700 * time.Millisecond)
	slowHTTP.Store(false)

	execMu.Lock()
	if len(execSIDs) != 2 || execSIDs[1] != 12 {
		t.Fatalf("slow HTTP + echo expected [11 12], got %v", execSIDs)
	}
	execMu.Unlock()

	// 3. Force-close broker socket to simulate disconnect -> must reconnect cleanly without crashing
	_ = conn1.Close()
	var conn2 net.Conn
	select {
	case conn2 = <-broker.connReady:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for automatic MQTT reconnect")
	}

	// Verify command still works after reconnect
	if err := broker.pushToClient(conn2, "lamp002", "on", 0); err != nil {
		t.Fatal(err)
	}
	time.Sleep(400 * time.Millisecond)
	execMu.Lock()
	if len(execSIDs) != 3 || execSIDs[2] != 11 {
		t.Fatalf("post-reconnect expected [11 12 11], got %v", execSIDs)
	}
	execMu.Unlock()

	// 4. Graceful shutdown
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("bridge did not stop gracefully")
	}
}
