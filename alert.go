package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Alerter struct {
	cfg      AlertConfig
	log      *Logger
	client   *http.Client
	mu       sync.Mutex
	lastSent map[string]time.Time
	nowFn    func() time.Time
}

func NewAlerter(cfg AlertConfig, log *Logger) *Alerter {
	return &Alerter{
		cfg: cfg,
		log: log,
		client: &http.Client{
			Timeout: 5 * time.Second,
		},
		lastSent: make(map[string]time.Time),
		nowFn:    time.Now,
	}
}

func (a *Alerter) Enabled() bool {
	return strings.TrimSpace(a.cfg.FeishuWebhook) != ""
}

// Notify sends an alert to the configured Feishu webhook with per-key cooldown.
// If key is empty or bypassCooldown is true, cooldown is skipped (useful for recovery notices).
func (a *Alerter) Notify(ctx context.Context, key, title, detail string, bypassCooldown bool) {
	if !a.Enabled() {
		return
	}
	now := a.nowFn()
	if !bypassCooldown && key != "" {
		a.mu.Lock()
		if last, ok := a.lastSent[key]; ok && now.Sub(last) < time.Duration(a.cfg.CooldownSec)*time.Second {
			a.mu.Unlock()
			return
		}
		a.lastSent[key] = now
		a.mu.Unlock()
	}

	payload := map[string]any{
		"msg_type": "text",
		"content": map[string]string{
			"text": fmt.Sprintf("[家超睡眠灯桥接] %s\n时间: %s\n详情: %s",
				title, now.Format("2006-01-02 15:04:05"), detail),
		},
	}
	if secret := strings.TrimSpace(a.cfg.FeishuSecret); secret != "" {
		ts := strconv.FormatInt(now.Unix(), 10)
		payload["timestamp"] = ts
		payload["sign"] = feishuSign(ts, secret)
	}

	body, err := json.Marshal(payload)
	if err != nil {
		a.log.Error("告警序列化失败: %v", err)
		return
	}

	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, a.cfg.FeishuWebhook, bytes.NewReader(body))
	if err != nil {
		a.log.Error("创建飞书告警请求失败: %v", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := a.client.Do(req)
	if err != nil {
		a.log.Warn("发送飞书告警失败: %v", err)
		return
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.StatusCode >= 300 {
		a.log.Warn("飞书告警返回 HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
		return
	}
	a.log.Info("已发送飞书告警: %s", title)
}

func feishuSign(timestamp, secret string) string {
	strToSign := timestamp + "\n" + secret
	mac := hmac.New(sha256.New, []byte(strToSign))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}
