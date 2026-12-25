package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

const (
	mqttPktConnect    = 1
	mqttPktConnAck    = 2
	mqttPktPublish    = 3
	mqttPktPubAck     = 4
	mqttPktPubRec     = 5
	mqttPktPubRel     = 6
	mqttPktPubComp    = 7
	mqttPktSubscribe  = 8
	mqttPktSubAck     = 9
	mqttPktPingReq    = 12
	mqttPktPingResp   = 13
	mqttPktDisconnect = 14

	mqttMaxPayload = 1 << 20 // 1MB guard
)

type MQTTMessage struct {
	Topic   string
	Payload []byte
	QoS     byte
	Retain  bool
}

type MQTTOptions struct {
	Host      string
	Port      int
	ClientID  string
	KeepAlive time.Duration
	TLSConfig *tls.Config
}

// MQTTSession represents a single active MQTT 3.1.1 over TLS connection.
type MQTTSession struct {
	conn      net.Conn
	br        *bufio.Reader
	writeMu   sync.Mutex
	pktID     atomic.Uint32
	keepAlive time.Duration
	closed    atomic.Bool
}

func DialMQTT(ctx context.Context, opts MQTTOptions) (*MQTTSession, error) {
	if opts.KeepAlive <= 0 {
		opts.KeepAlive = 60 * time.Second
	}
	tlsCfg := opts.TLSConfig
	if tlsCfg == nil {
		tlsCfg = &tls.Config{
			ServerName: opts.Host,
			MinVersion: tls.VersionTLS12,
		}
	} else {
		tlsCfg = tlsCfg.Clone()
		if tlsCfg.ServerName == "" {
			tlsCfg.ServerName = opts.Host
		}
		if tlsCfg.MinVersion == 0 {
			tlsCfg.MinVersion = tls.VersionTLS12
		}
	}

	addr := net.JoinHostPort(opts.Host, fmt.Sprintf("%d", opts.Port))
	dialer := &tls.Dialer{
		NetDialer: &net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		},
		Config: tlsCfg,
	}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("TLS 连接 %s 失败: %w", addr, err)
	}

	sess := &MQTTSession{
		conn:      conn,
		br:        bufio.NewReaderSize(conn, 4096),
		keepAlive: opts.KeepAlive,
	}

	// Send CONNECT
	connectPkt, err := encodeConnect(opts.ClientID, uint16(opts.KeepAlive.Seconds()))
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := sess.writePacket(connectPkt, 10*time.Second); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("发送 CONNECT 失败: %w", err)
	}

	// Wait for CONNACK
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	pktType, _, payload, err := readMQTTPacket(sess.br)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("读取 CONNACK 失败: %w", err)
	}
	if pktType != mqttPktConnAck || len(payload) != 2 {
		_ = conn.Close()
		return nil, fmt.Errorf("收到非法 CONNACK (type=%d, len=%d)", pktType, len(payload))
	}
	if rc := payload[1]; rc != 0 {
		_ = conn.Close()
		return nil, fmt.Errorf("MQTT 连接被拒绝 rc=%d (%s)", rc, connAckReason(rc))
	}

	return sess, nil
}

func (s *MQTTSession) nextPacketID() uint16 {
	for {
		v := uint16(s.pktID.Add(1))
		if v != 0 {
			return v
		}
	}
}

func (s *MQTTSession) writePacket(data []byte, timeout time.Duration) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.closed.Load() {
		return net.ErrClosed
	}
	if timeout > 0 {
		_ = s.conn.SetWriteDeadline(time.Now().Add(timeout))
	}
	_, err := s.conn.Write(data)
	return err
}

func (s *MQTTSession) Subscribe(topics []string) ([]byte, error) {
	if len(topics) == 0 {
		return nil, nil
	}
	id := s.nextPacketID()
	pkt, err := encodeSubscribe(id, topics)
	if err != nil {
		return nil, err
	}
	if err := s.writePacket(pkt, 10*time.Second); err != nil {
		return nil, fmt.Errorf("发送 SUBSCRIBE 失败: %w", err)
	}

	// Read packets until matching SUBACK (broker might send retained PUBLISH before SUBACK)
	_ = s.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	for {
		pktType, _, payload, err := readMQTTPacket(s.br)
		if err != nil {
			return nil, fmt.Errorf("等待 SUBACK 失败: %w", err)
		}
		if pktType == mqttPktSubAck {
			if len(payload) < 2+len(topics) {
				return nil, fmt.Errorf("SUBACK 长度异常: %d", len(payload))
			}
			ackID := binary.BigEndian.Uint16(payload[:2])
			if ackID != id {
				continue
			}
			rcs := make([]byte, len(topics))
			copy(rcs, payload[2:2+len(topics)])
			return rcs, nil
		}
	}
}

func (s *MQTTSession) PublishQoS0(topic string, payload []byte) error {
	pkt, err := encodePublishQoS0(topic, payload)
	if err != nil {
		return err
	}
	return s.writePacket(pkt, 10*time.Second)
}

func (s *MQTTSession) SendPing() error {
	return s.writePacket([]byte{mqttPktPingReq << 4, 0x00}, 10*time.Second)
}

// Run blocks reading packets and maintaining keepalive until error or ctx cancellation.
func (s *MQTTSession) Run(ctx context.Context, onMsg func(MQTTMessage)) error {
	sessionDone := make(chan struct{})
	defer close(sessionDone)

	// Unblock Read immediately when ctx is canceled
	go func() {
		select {
		case <-ctx.Done():
			_ = s.Disconnect()
		case <-sessionDone:
		}
	}()

	// Periodic PINGREQ keepalive
	pingInterval := s.keepAlive / 2
	if pingInterval < 10*time.Second {
		pingInterval = 10 * time.Second
	}
	readWindow := s.keepAlive + 20*time.Second

	pingErrCh := make(chan error, 1)
	go func() {
		ticker := time.NewTicker(pingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-sessionDone:
				return
			case <-ticker.C:
				if err := s.SendPing(); err != nil {
					select {
					case pingErrCh <- err:
					default:
					}
					_ = s.Close()
					return
				}
			}
		}
	}()

	for {
		_ = s.conn.SetReadDeadline(time.Now().Add(readWindow))
		pktType, flags, payload, err := readMQTTPacket(s.br)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			select {
			case perr := <-pingErrCh:
				return fmt.Errorf("心跳发送失败: %w", perr)
			default:
			}
			return err
		}

		switch pktType {
		case mqttPktPublish:
			msg, pktID, perr := decodePublish(flags, payload)
			if perr != nil {
				return fmt.Errorf("解析 PUBLISH 失败: %w", perr)
			}
			if msg.QoS == 1 {
				ack := []byte{mqttPktPubAck << 4, 0x02, byte(pktID >> 8), byte(pktID)}
				_ = s.writePacket(ack, 5*time.Second)
			} else if msg.QoS == 2 {
				rec := []byte{mqttPktPubRec << 4, 0x02, byte(pktID >> 8), byte(pktID)}
				_ = s.writePacket(rec, 5*time.Second)
			}
			if onMsg != nil {
				onMsg(msg)
			}
		case mqttPktPubRel:
			if len(payload) == 2 {
				comp := []byte{mqttPktPubComp << 4, 0x02, payload[0], payload[1]}
				_ = s.writePacket(comp, 5*time.Second)
			}
		case mqttPktPingResp, mqttPktPubAck, mqttPktSubAck:
			// Expected control acknowledgements
		}
	}
}

func (s *MQTTSession) Disconnect() error {
	if s.closed.CompareAndSwap(false, true) {
		s.writeMu.Lock()
		_ = s.conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
		_, _ = s.conn.Write([]byte{mqttPktDisconnect << 4, 0x00})
		s.writeMu.Unlock()
		return s.conn.Close()
	}
	return nil
}

func (s *MQTTSession) Close() error {
	if s.closed.CompareAndSwap(false, true) {
		return s.conn.Close()
	}
	return nil
}

// --- MQTT 3.1.1 Packet Codec ---

func encodeConnect(clientID string, keepAliveSec uint16) ([]byte, error) {
	if len(clientID) > 65535 {
		return nil, errors.New("clientID 过长")
	}
	var body bytes.Buffer
	writeMQTTString(&body, "MQTT")
	body.WriteByte(0x04) // MQTT 3.1.1
	body.WriteByte(0x02) // Clean Session = 1
	body.WriteByte(byte(keepAliveSec >> 8))
	body.WriteByte(byte(keepAliveSec))
	writeMQTTString(&body, clientID)
	return framePacket(mqttPktConnect<<4, body.Bytes())
}

func encodeSubscribe(pktID uint16, topics []string) ([]byte, error) {
	var body bytes.Buffer
	body.WriteByte(byte(pktID >> 8))
	body.WriteByte(byte(pktID))
	for _, t := range topics {
		if len(t) == 0 || len(t) > 65535 {
			return nil, fmt.Errorf("无效主题: %q", t)
		}
		writeMQTTString(&body, t)
		body.WriteByte(0x00) // Requested QoS 0
	}
	// MQTT 3.1.1: SUBSCRIBE fixed header flags MUST be 0010 (0x82)
	return framePacket((mqttPktSubscribe<<4)|0x02, body.Bytes())
}

func encodePublishQoS0(topic string, payload []byte) ([]byte, error) {
	if len(topic) == 0 || len(topic) > 65535 {
		return nil, fmt.Errorf("无效主题: %q", topic)
	}
	var body bytes.Buffer
	body.Grow(2 + len(topic) + len(payload))
	writeMQTTString(&body, topic)
	body.Write(payload)
	return framePacket(mqttPktPublish<<4, body.Bytes())
}

func decodePublish(flags byte, data []byte) (MQTTMessage, uint16, error) {
	if len(data) < 2 {
		return MQTTMessage{}, 0, errors.New("PUBLISH 缺少主题长度")
	}
	topicLen := int(binary.BigEndian.Uint16(data[:2]))
	if len(data) < 2+topicLen {
		return MQTTMessage{}, 0, errors.New("PUBLISH 主题截断")
	}
	topic := string(data[2 : 2+topicLen])
	pos := 2 + topicLen
	qos := (flags >> 1) & 0x03
	var pktID uint16
	if qos > 0 {
		if len(data) < pos+2 {
			return MQTTMessage{}, 0, errors.New("PUBLISH 缺少 PacketID")
		}
		pktID = binary.BigEndian.Uint16(data[pos : pos+2])
		pos += 2
	}
	payload := make([]byte, len(data)-pos)
	copy(payload, data[pos:])
	return MQTTMessage{
		Topic:   topic,
		Payload: payload,
		QoS:     qos,
		Retain:  (flags & 0x01) != 0,
	}, pktID, nil
}

func writeMQTTString(b *bytes.Buffer, s string) {
	b.WriteByte(byte(len(s) >> 8))
	b.WriteByte(byte(len(s)))
	b.WriteString(s)
}

func framePacket(fixedHeader byte, body []byte) ([]byte, error) {
	remLen, err := encodeRemainingLength(len(body))
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, 1+len(remLen)+len(body))
	out = append(out, fixedHeader)
	out = append(out, remLen...)
	out = append(out, body...)
	return out, nil
}

func encodeRemainingLength(n int) ([]byte, error) {
	if n < 0 || n > 268435455 {
		return nil, fmt.Errorf("MQTT 报文长度越界: %d", n)
	}
	var out []byte
	for {
		b := byte(n % 128)
		n /= 128
		if n > 0 {
			b |= 0x80
		}
		out = append(out, b)
		if n == 0 {
			break
		}
	}
	return out, nil
}

func readMQTTPacket(r *bufio.Reader) (pktType byte, flags byte, payload []byte, err error) {
	hdr, err := r.ReadByte()
	if err != nil {
		return 0, 0, nil, err
	}
	pktType = hdr >> 4
	flags = hdr & 0x0f

	remLen, err := decodeRemainingLength(r)
	if err != nil {
		return 0, 0, nil, err
	}
	if remLen > mqttMaxPayload {
		return 0, 0, nil, fmt.Errorf("MQTT 报文超过最大限制: %d", remLen)
	}
	if remLen == 0 {
		return pktType, flags, nil, nil
	}
	payload = make([]byte, remLen)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, 0, nil, err
	}
	return pktType, flags, payload, nil
}

func decodeRemainingLength(r *bufio.Reader) (int, error) {
	mult := 1
	val := 0
	for i := 0; i < 4; i++ {
		b, err := r.ReadByte()
		if err != nil {
			return 0, err
		}
		val += int(b&0x7f) * mult
		if (b & 0x80) == 0 {
			return val, nil
		}
		mult *= 128
	}
	return 0, errors.New("非法的 MQTT Remaining Length")
}

func connAckReason(rc byte) string {
	switch rc {
	case 1:
		return "unacceptable protocol version"
	case 2:
		return "identifier rejected"
	case 3:
		return "server unavailable"
	case 4:
		return "bad user name or password"
	case 5:
		return "not authorized"
	default:
		return "unknown"
	}
}
