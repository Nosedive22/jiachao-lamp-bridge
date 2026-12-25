package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type tokenCache struct {
	Token    string `json:"token"`
	ExpireAt int64  `json:"expireAt"`
}

type JiachaoClient struct {
	cfg        JiachaoConfig
	tokenPath  string
	httpClient *http.Client
	log        *Logger

	mu        sync.Mutex
	cached    tokenCache
	cachedMod time.Time
	nowFn     func() time.Time
}

type DeviceInfoResult struct {
	StatusCode int
	RawBody    string
	DevIDInt   int64  `json:"devIdInt"`
	ID         string `json:"ID"`
	Alias      string `json:"alias"`
	DType      string `json:"dtype"`
	RoomName   string `json:"roomName"`
}

type DeviceListItem struct {
	DevIDInt  json.Number `json:"devIdInt"`
	ID        string      `json:"ID"`
	ProductID string      `json:"product_id"`
	DType     string      `json:"dtype"`
	Alias     string      `json:"alias"`
	RoomName  string      `json:"roomName"`
	UserAuth  string      `json:"userAuth"`
}

type ExecResult struct {
	StatusCode int
	RawBody    string
	Success    bool
	Latency    time.Duration
}

type HealthResult struct {
	DeviceAlias    string
	DevIDInt       int64
	TokenExpireAt  int64
	TokenRemain    time.Duration
	TokenRefreshed bool
}

func NewJiachaoClient(cfg JiachaoConfig, tokenPath string, log *Logger) *JiachaoClient {
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: cfg.InsecureSkipVerify,
		},
		MaxIdleConns:        4,
		MaxIdleConnsPerHost: 2,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 5 * time.Second,
	}
	return &JiachaoClient{
		cfg:       cfg,
		tokenPath: tokenPath,
		httpClient: &http.Client{
			Transport: tr,
			Timeout:   time.Duration(cfg.TimeoutSec) * time.Second,
		},
		log:   log,
		nowFn: time.Now,
	}
}

func (c *JiachaoClient) CloseIdleConnections() {
	c.httpClient.CloseIdleConnections()
}

func (c *JiachaoClient) doRequest(ctx context.Context, method, path string, body any, token string) (int, string, error) {
	var bodyBytes []byte
	if body != nil {
		var err error
		bodyBytes, err = json.Marshal(body)
		if err != nil {
			return 0, "", fmt.Errorf("marshal body: %w", err)
		}
	}

	fullURL := c.cfg.BaseURL + path
	attempts := c.cfg.MaxRetries + 1
	var lastErr error
	var lastStatus int
	var lastBody string

	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			backoff := time.Duration(300*(attempt*attempt)) * time.Millisecond
			select {
			case <-ctx.Done():
				return 0, "", ctx.Err()
			case <-time.After(backoff):
			}
		}

		var reader io.Reader
		if bodyBytes != nil {
			reader = bytes.NewReader(bodyBytes)
		}
		req, err := http.NewRequestWithContext(ctx, method, fullURL, reader)
		if err != nil {
			return 0, "", err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("brand", "jiachao")
		req.Header.Set("appver", "2.3.0")
		req.Header.Set("lang", "zh")
		req.Header.Set("User-Agent", "Dart/3.4 (dart:io)")
		if token != "" {
			// Must be "token:" header, NOT "Authorization: Bearer"
			req.Header.Set("token", token)
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				return 0, "", ctx.Err()
			}
			continue
		}
		raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		if rerr != nil {
			lastErr = rerr
			continue
		}
		lastStatus = resp.StatusCode
		lastBody = string(raw)
		lastErr = nil

		// Retry transient 5xx responses
		if resp.StatusCode >= 500 && attempt+1 < attempts {
			continue
		}
		return lastStatus, lastBody, nil
	}

	if lastErr != nil {
		return 0, "", lastErr
	}
	return lastStatus, lastBody, nil
}

// Login authenticates with DreamCatcher and atomically persists token.json when tokenPath is configured.
func (c *JiachaoClient) Login(ctx context.Context) (tokenCache, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.loginLocked(ctx)
}

func (c *JiachaoClient) loginLocked(ctx context.Context) (tokenCache, error) {
	phoneBrand := strings.TrimSpace(c.cfg.PhoneBrand)
	if phoneBrand == "" {
		phoneBrand = "Android"
	}
	uuid := strings.TrimSpace(c.cfg.UUID)
	if uuid == "" {
		uuid = "bridge001"
	}

	q := url.Values{}
	q.Set("countryCode", "+86")
	q.Set("name", c.cfg.Phone)
	q.Set("password", c.cfg.PasswordMD5)
	q.Set("os", "android")
	q.Set("osVer", "15")
	q.Set("app", "com.dc.jiachao")
	q.Set("appVer", "2.3.0")
	q.Set("phoneBrand", phoneBrand)
	q.Set("pushToken", "")
	q.Set("uuid", uuid)
	q.Set("lang", "zh")

	status, body, err := c.doRequest(ctx, http.MethodGet, "/v2/user/login?"+q.Encode(), nil, "")
	if err != nil {
		return tokenCache{}, fmt.Errorf("登录请求失败: %w", err)
	}
	if status != http.StatusOK {
		return tokenCache{}, fmt.Errorf("登录失败 HTTP %d: %s", status, truncate(body, 200))
	}

	var parsed struct {
		Token       string      `json:"token"`
		ExpireAt    json.Number `json:"expireAt"`
		LoginParams struct {
			Token string `json:"token"`
		} `json:"login_params"`
	}
	dec := json.NewDecoder(strings.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&parsed); err != nil {
		return tokenCache{}, fmt.Errorf("解析登录响应失败: %w", err)
	}

	tok := parsed.Token
	if tok == "" {
		tok = parsed.LoginParams.Token
	}
	if tok == "" {
		return tokenCache{}, fmt.Errorf("登录响应缺少 token: %s", truncate(body, 300))
	}

	exp := parseExpireNumber(parsed.ExpireAt)
	if exp <= 0 {
		exp = extractJWTExp(tok)
	}

	tc := tokenCache{
		Token:    tok,
		ExpireAt: exp,
	}
	if c.tokenPath != "" {
		if err := writeJSONAtomic(c.tokenPath, tc); err != nil {
			c.log.Warn("写入 token.json 失败（不影响内存缓存）: %v", err)
		} else if st, serr := os.Stat(c.tokenPath); serr == nil {
			c.cachedMod = st.ModTime()
		}
	}
	c.cached = tc
	c.log.Info("家超登录成功，token 有效期至 %s", formatUnix(exp))
	return tc, nil
}

// GetToken returns a valid token, proactively refreshing before expiry or on demand.
func (c *JiachaoClient) GetToken(ctx context.Context, forceRefresh bool) (tokenCache, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if !forceRefresh {
		c.loadDiskTokenIfNewerLocked()
		if c.isTokenValidLocked(c.cached) {
			return c.cached, false, nil
		}
	}
	tc, err := c.loginLocked(ctx)
	return tc, err == nil, err
}

func (c *JiachaoClient) loadDiskTokenIfNewerLocked() {
	if c.tokenPath == "" {
		return
	}
	st, err := os.Stat(c.tokenPath)
	if err != nil {
		return
	}
	if c.cached.Token != "" && !st.ModTime().After(c.cachedMod) {
		return
	}
	raw, err := os.ReadFile(c.tokenPath)
	if err != nil {
		return
	}
	var disk struct {
		Token    string      `json:"token"`
		ExpireAt json.Number `json:"expireAt"`
	}
	dec := json.NewDecoder(strings.NewReader(strings.TrimPrefix(string(raw), "\ufeff")))
	dec.UseNumber()
	if err := dec.Decode(&disk); err != nil || disk.Token == "" {
		return
	}
	exp := parseExpireNumber(disk.ExpireAt)
	if exp <= 0 {
		exp = extractJWTExp(disk.Token)
	}
	c.cached = tokenCache{Token: disk.Token, ExpireAt: exp}
	c.cachedMod = st.ModTime()
}

func (c *JiachaoClient) isTokenValidLocked(tc tokenCache) bool {
	if tc.Token == "" {
		return false
	}
	exp := tc.ExpireAt
	if exp <= 0 {
		exp = extractJWTExp(tc.Token)
	}
	// Never assume a token without verifiable expiry is valid forever.
	if exp <= 0 {
		return false
	}
	return c.nowFn().Unix() < exp-c.cfg.TokenRefreshBeforeSec
}

// ListDevices queries GET /v2/user/device/list so users can easily discover device_id and dtype.
func (c *JiachaoClient) ListDevices(ctx context.Context) ([]DeviceListItem, error) {
	tc, refreshed, err := c.GetToken(ctx, false)
	if err != nil {
		return nil, err
	}

	status, body, err := c.doRequest(ctx, http.MethodGet, "/v2/user/device/list", nil, tc.Token)
	if err != nil {
		return nil, err
	}
	if isAuthStatus(status) && !refreshed {
		c.log.Warn("查询设备列表返回认证错误 HTTP %d，尝试重新登录后重试", status)
		tc, _, err = c.GetToken(ctx, true)
		if err != nil {
			return nil, err
		}
		status, body, err = c.doRequest(ctx, http.MethodGet, "/v2/user/device/list", nil, tc.Token)
		if err != nil {
			return nil, err
		}
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("查询设备列表失败 HTTP %d: %s", status, truncate(body, 200))
	}

	var resp struct {
		List []DeviceListItem `json:"list"`
	}
	dec := json.NewDecoder(strings.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&resp); err != nil {
		return nil, fmt.Errorf("解析设备列表失败: %w", err)
	}
	return resp.List, nil
}

func (c *JiachaoClient) ExecCmd(ctx context.Context, sid int) (ExecResult, error) {
	start := time.Now()
	tc, _, err := c.GetToken(ctx, false)
	if err != nil {
		return ExecResult{Latency: time.Since(start)}, err
	}

	payload := map[string]any{
		"deviceIds": c.cfg.DeviceID, // must be string
		"sid":       sid,            // must be number
		"dtype":     c.cfg.DType,
	}

	status, body, err := c.doRequest(ctx, http.MethodPut, "/v2/smart/device/exec", payload, tc.Token)
	if err != nil {
		return ExecResult{Latency: time.Since(start)}, err
	}
	if isAuthStatus(status) {
		c.log.Warn("家超 exec 返回认证错误 HTTP %d，尝试重新登录后重试", status)
		tc, _, err = c.GetToken(ctx, true)
		if err != nil {
			return ExecResult{StatusCode: status, RawBody: body, Latency: time.Since(start)}, err
		}
		status, body, err = c.doRequest(ctx, http.MethodPut, "/v2/smart/device/exec", payload, tc.Token)
		if err != nil {
			return ExecResult{Latency: time.Since(start)}, err
		}
	}

	ok := false
	if status == http.StatusOK {
		var resp struct {
			Result string `json:"result"`
		}
		if json.Unmarshal([]byte(body), &resp) == nil && resp.Result == "success" {
			ok = true
		}
	}
	return ExecResult{
		StatusCode: status,
		RawBody:    body,
		Success:    ok,
		Latency:    time.Since(start),
	}, nil
}

func (c *JiachaoClient) TurnOn(ctx context.Context) (ExecResult, error) {
	return c.ExecCmd(ctx, c.cfg.SIDOpen)
}

func (c *JiachaoClient) TurnOff(ctx context.Context) (ExecResult, error) {
	return c.ExecCmd(ctx, c.cfg.SIDClose)
}

func (c *JiachaoClient) DeviceInfo(ctx context.Context, token string) (DeviceInfoResult, error) {
	if token == "" {
		tc, _, err := c.GetToken(ctx, false)
		if err != nil {
			return DeviceInfoResult{}, err
		}
		token = tc.Token
	}
	path := "/v2/user/device/deviceInfo?devId=" + url.QueryEscape(c.cfg.DeviceID)
	status, body, err := c.doRequest(ctx, http.MethodGet, path, nil, token)
	if err != nil {
		return DeviceInfoResult{}, err
	}
	res := DeviceInfoResult{
		StatusCode: status,
		RawBody:    body,
	}
	if status == http.StatusOK {
		_ = json.Unmarshal([]byte(body), &res)
	}
	return res, nil
}

// HealthCheck verifies token freshness (proactively refreshing near expiry) and calls
// read-only deviceInfo to detect early server-side token revocation.
func (c *JiachaoClient) HealthCheck(ctx context.Context) (HealthResult, error) {
	tc, refreshed, err := c.GetToken(ctx, false)
	if err != nil {
		return HealthResult{}, fmt.Errorf("获取 token 失败: %w", err)
	}

	expectedID, _ := strconv.ParseInt(c.cfg.DeviceID, 10, 64)
	info, err := c.DeviceInfo(ctx, tc.Token)
	if err != nil {
		return HealthResult{}, fmt.Errorf("查询 deviceInfo 失败: %w", err)
	}

	validInfo := info.StatusCode == http.StatusOK && (expectedID == 0 || info.DevIDInt == expectedID)
	if !validInfo && !refreshed {
		c.log.Warn("自检 deviceInfo 异常 (HTTP %d, devIdInt=%d)，强制刷新 token 重试", info.StatusCode, info.DevIDInt)
		tc, _, err = c.GetToken(ctx, true)
		if err != nil {
			return HealthResult{}, fmt.Errorf("自检强制登录失败: %w", err)
		}
		refreshed = true
		info, err = c.DeviceInfo(ctx, tc.Token)
		if err != nil {
			return HealthResult{}, fmt.Errorf("刷新后查询 deviceInfo 失败: %w", err)
		}
		validInfo = info.StatusCode == http.StatusOK && (expectedID == 0 || info.DevIDInt == expectedID)
	}
	if !validInfo {
		return HealthResult{}, fmt.Errorf("deviceInfo 校验未通过 HTTP %d: %s", info.StatusCode, truncate(info.RawBody, 200))
	}

	exp := tc.ExpireAt
	if exp <= 0 {
		exp = extractJWTExp(tc.Token)
	}
	remain := time.Duration(exp-c.nowFn().Unix()) * time.Second
	return HealthResult{
		DeviceAlias:    info.Alias,
		DevIDInt:       info.DevIDInt,
		TokenExpireAt:  exp,
		TokenRemain:    remain,
		TokenRefreshed: refreshed,
	}, nil
}

func isAuthStatus(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusForbidden || status == 465
}

func parseExpireNumber(n json.Number) int64 {
	if n == "" {
		return 0
	}
	if v, err := n.Int64(); err == nil {
		return v
	}
	if f, err := n.Float64(); err == nil {
		return int64(f)
	}
	return 0
}

func extractJWTExp(tok string) int64 {
	parts := strings.Split(tok, ".")
	if len(parts) < 2 {
		return 0
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		// Fallback for padded base64
		raw, err = base64.URLEncoding.DecodeString(parts[1])
		if err != nil {
			return 0
		}
	}
	var claims struct {
		Exp json.Number `json:"exp"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&claims); err != nil {
		return 0
	}
	return parseExpireNumber(claims.Exp)
}

func writeJSONAtomic(path string, v any) error {
	if path == "" {
		return errors.New("empty path")
	}
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp.%d.%d", path, os.Getpid(), time.Now().UnixNano())
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}

	var lastErr error
	for i := 0; i < 3; i++ {
		if err := os.Rename(tmp, path); err == nil {
			return nil
		} else {
			lastErr = err
			time.Sleep(50 * time.Millisecond)
		}
	}
	_ = os.Remove(tmp)
	return lastErr
}

func truncate(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= maxLen {
		return s
	}
	return string(r[:maxLen]) + "..."
}

func formatUnix(ts int64) string {
	if ts <= 0 {
		return "unknown"
	}
	return time.Unix(ts, 0).Format("2006-01-02 15:04:05")
}
