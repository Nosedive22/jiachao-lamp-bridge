package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type lampCommand struct {
	raw    string
	action string // "on" or "off"
	topic  string
}

type Bridge struct {
	cfg     *Config
	jiachao *JiachaoClient
	log     *Logger
	alerter *Alerter

	// Optional overrides for testing
	tlsConfig  *tls.Config
	minBackoff time.Duration
	maxBackoff time.Duration
	nowFn      func() time.Time
	cmdCh      chan lampCommand
	activeSess atomic.Pointer[MQTTSession]

	stateMu        sync.Mutex
	lastCmdAction  string
	lastCmdAt      time.Time
	lastPubPayload string
	lastPubAt      time.Time
}

func NewBridge(cfg *Config, jiachao *JiachaoClient, log *Logger, alerter *Alerter) *Bridge {
	return &Bridge{
		cfg:        cfg,
		jiachao:    jiachao,
		log:        log,
		alerter:    alerter,
		minBackoff: 5 * time.Second,
		maxBackoff: 60 * time.Second,
		nowFn:      time.Now,
		cmdCh:      make(chan lampCommand, 8),
	}
}

func (b *Bridge) Run(ctx context.Context) {
	b.log.Info("巴法云桥接启动: version=%s uid=%s topic=%s subscribe_set=%v",
		AppVersion, maskSecret(b.cfg.Bemfa.UID), b.cfg.Bemfa.Topic, b.cfg.Bemfa.SubscribeSetTopic)

	var wg sync.WaitGroup

	// 1. Dedicated command worker so DreamCatcher HTTP never blocks MQTT keepalive
	wg.Add(1)
	go func() {
		defer wg.Done()
		b.runCommandWorker(ctx)
	}()

	// 2. Periodic token + deviceInfo healthcheck
	if b.cfg.HealthCheck.Enabled {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b.runHealthCheckLoop(ctx)
		}()
	}

	// 3. MQTT connect / reconnect loop (never exits on transient network failures)
	b.runMQTTLoop(ctx)

	wg.Wait()
	b.jiachao.CloseIdleConnections()
	b.log.Info("巴法云桥接已停止")
}

func (b *Bridge) runMQTTLoop(ctx context.Context) {
	backoff := b.minBackoff
	setTopic := b.cfg.Bemfa.Topic + "/set"

	var disconnectedSince time.Time
	disconnectAlerted := false

	for {
		if ctx.Err() != nil {
			return
		}

		sess, err := DialMQTT(ctx, MQTTOptions{
			Host:      b.cfg.Bemfa.Host,
			Port:      b.cfg.Bemfa.Port,
			ClientID:  b.cfg.Bemfa.UID,
			KeepAlive: time.Duration(b.cfg.Bemfa.KeepAliveSec) * time.Second,
			TLSConfig: b.tlsConfig,
		})
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			b.log.Warn("连接巴法云失败: %v（%s 后重试）", err, backoff)
			disconnectedSince, disconnectAlerted = b.trackDisconnectAlert(ctx, disconnectedSince, disconnectAlerted, err.Error())
			if !sleepCtx(ctx, backoff) {
				return
			}
			backoff = nextBackoff(backoff, b.maxBackoff)
			continue
		}

		reqTopics := []string{b.cfg.Bemfa.Topic}
		if b.cfg.Bemfa.SubscribeSetTopic {
			reqTopics = append(reqTopics, setTopic)
		}
		rcs, err := sess.Subscribe(reqTopics)
		if err != nil || len(rcs) == 0 || rcs[0] == 0x80 {
			_ = sess.Close()
			if ctx.Err() != nil {
				return
			}
			if err == nil {
				err = fmt.Errorf("主主题 %s 订阅被拒绝 (0x80)", b.cfg.Bemfa.Topic)
			}
			b.log.Warn("订阅巴法云主题失败: %v（%s 后重试）", err, backoff)
			disconnectedSince, disconnectAlerted = b.trackDisconnectAlert(ctx, disconnectedSince, disconnectAlerted, err.Error())
			if !sleepCtx(ctx, backoff) {
				return
			}
			backoff = nextBackoff(backoff, b.maxBackoff)
			continue
		}
		subscribed := []string{b.cfg.Bemfa.Topic}
		if len(reqTopics) > 1 {
			if rcs[1] == 0x80 {
				b.log.Warn("附加主题 %s 订阅被拒 (0x80)，不影响主主题接收", setTopic)
			} else {
				subscribed = append(subscribed, setTopic)
			}
		}

		connectedAt := b.nowFn()
		b.activeSess.Store(sess)
		b.log.Info("已连接巴法云，订阅 %s", strings.Join(subscribed, " 和 "))
		if disconnectAlerted {
			downtime := connectedAt.Sub(disconnectedSince).Round(time.Second)
			b.alerter.Notify(ctx, "mqtt_disconnect", "巴法云连接已恢复",
				fmt.Sprintf("断线持续 %s 后重新连接成功", downtime), true)
		}
		disconnectedSince = time.Time{}
		disconnectAlerted = false

		runErr := sess.Run(ctx, func(msg MQTTMessage) {
			b.handleIncoming(msg)
		})
		b.activeSess.CompareAndSwap(sess, nil)
		_ = sess.Close()

		if ctx.Err() != nil {
			return
		}

		// Reset backoff if session stayed healthy for >= 60s
		if b.nowFn().Sub(connectedAt) >= 60*time.Second {
			backoff = b.minBackoff
		}
		b.log.Warn("巴法云 MQTT 断开: %v（%s 后自动重连）", runErr, backoff)
		disconnectedSince, disconnectAlerted = b.trackDisconnectAlert(ctx, disconnectedSince, disconnectAlerted, runErr.Error())

		if !sleepCtx(ctx, backoff) {
			return
		}
		backoff = nextBackoff(backoff, b.maxBackoff)
	}
}

func (b *Bridge) trackDisconnectAlert(ctx context.Context, since time.Time, alerted bool, reason string) (time.Time, bool) {
	now := b.nowFn()
	if since.IsZero() {
		since = now
	}
	threshold := time.Duration(b.cfg.Alert.DisconnectAlertAfterSec) * time.Second
	if !alerted && now.Sub(since) >= threshold {
		b.alerter.Notify(ctx, "mqtt_disconnect", "巴法云持续断线告警",
			fmt.Sprintf("已连续断线 %s，最近错误: %s", now.Sub(since).Round(time.Second), reason), false)
		alerted = true
	}
	return since, alerted
}

// handleIncoming runs on the MQTT read loop and must stay non-blocking.
func (b *Bridge) handleIncoming(msg MQTTMessage) {
	text := strings.TrimSpace(string(msg.Payload))
	if text == "" {
		return
	}

	setTopic := b.cfg.Bemfa.Topic + "/set"
	now := b.nowFn()

	// 1. Suppress our own status echo published to topic/set (independent of HTTP latency!)
	b.stateMu.Lock()
	if msg.Topic == setTopic && b.lastPubPayload == text && now.Sub(b.lastPubAt) < 5*time.Second {
		b.stateMu.Unlock()
		return
	}
	b.stateMu.Unlock()

	// 2. Parse action
	action, supported := parseAction(text)
	if !supported {
		b.log.Warn("未知指令，忽略: %q (topic=%s)", text, msg.Topic)
		return
	}

	// 3. Deduplicate identical normalized action within 2s (handles topic + topic/set duplicates and on#... normalization)
	b.stateMu.Lock()
	if b.lastCmdAction == action && now.Sub(b.lastCmdAt) < 2*time.Second {
		b.stateMu.Unlock()
		return
	}
	b.lastCmdAction = action
	b.lastCmdAt = now
	b.stateMu.Unlock()

	if strings.HasPrefix(text, "on#") {
		b.log.Warn("亮度/色温参数暂不支持，按开灯处理: %q", text)
	}
	b.log.Info("收到指令: %q (topic=%s)", text, msg.Topic)

	cmd := lampCommand{
		raw:    text,
		action: action,
		topic:  msg.Topic,
	}
	select {
	case b.cmdCh <- cmd:
	default:
		b.log.Error("指令队列已满，丢弃指令: %q", text)
	}
}

func (b *Bridge) runCommandWorker(ctx context.Context) {
	setTopic := b.cfg.Bemfa.Topic + "/set"
	for {
		select {
		case <-ctx.Done():
			return
		case cmd := <-b.cmdCh:
			var (
				res ExecResult
				err error
			)
			if cmd.action == "on" {
				res, err = b.jiachao.TurnOn(ctx)
			} else {
				res, err = b.jiachao.TurnOff(ctx)
			}
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				b.log.Error("执行 %s 失败 (%dms): %v", cmd.action, res.Latency.Milliseconds(), err)
				b.alerter.Notify(ctx, "exec_fail", "开关灯执行失败",
					fmt.Sprintf("指令=%s 错误=%v", cmd.action, err), false)
				continue
			}

			b.log.Info("家超返回 HTTP %d (%dms): %s", res.StatusCode, res.Latency.Milliseconds(), truncate(res.RawBody, 120))
			if !res.Success {
				b.log.Error("家超返回非 success，不上报状态: %s", truncate(res.RawBody, 200))
				b.alerter.Notify(ctx, "exec_fail", "家超接口返回异常",
					fmt.Sprintf("指令=%s HTTP %d: %s", cmd.action, res.StatusCode, truncate(res.RawBody, 120)), false)
				continue
			}

			// Record published state BEFORE sending so our own /set echo is always filtered
			b.stateMu.Lock()
			b.lastPubPayload = cmd.action
			b.lastPubAt = b.nowFn()
			b.stateMu.Unlock()

			if sess := b.activeSess.Load(); sess != nil {
				if perr := sess.PublishQoS0(setTopic, []byte(cmd.action)); perr != nil {
					b.log.Warn("已执行 %s，但上报状态到 %s 失败: %v", cmd.action, setTopic, perr)
				} else {
					b.log.Info("已执行 %s，状态已上报", cmd.action)
				}
			}
		}
	}
}

func (b *Bridge) runHealthCheckLoop(ctx context.Context) {
	// Initial check 60s after startup to avoid slowing down cold boot
	if !sleepCtx(ctx, 60*time.Second) {
		return
	}
	b.doHealthCheck(ctx)

	interval := time.Duration(b.cfg.HealthCheck.IntervalHours) * time.Hour
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			b.doHealthCheck(ctx)
		}
	}
}

func (b *Bridge) doHealthCheck(ctx context.Context) {
	res, err := b.jiachao.HealthCheck(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		b.log.Error("定时自检失败: %v", err)
		b.alerter.Notify(ctx, "healthcheck", "定时自检 / Token 校验失败", err.Error(), false)
		return
	}
	days := res.TokenRemain.Hours() / 24.0
	b.log.Info("定时自检通过: 设备=%s(%d) token剩余=%.1f天 已刷新=%v",
		res.DeviceAlias, res.DevIDInt, days, res.TokenRefreshed)
}

func parseAction(text string) (string, bool) {
	switch {
	case text == "on":
		return "on", true
	case text == "off":
		return "off", true
	case strings.HasPrefix(text, "on#"):
		return "on", true
	default:
		return "", false
	}
}

func nextBackoff(cur, max time.Duration) time.Duration {
	n := cur * 2
	if n > max {
		return max
	}
	return n
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
