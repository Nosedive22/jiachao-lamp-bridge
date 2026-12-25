package main

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type Config struct {
	Bemfa       BemfaConfig       `json:"bemfa"`
	Jiachao     JiachaoConfig     `json:"jiachao"`
	HealthCheck HealthCheckConfig `json:"healthcheck"`
	Logging     LoggingConfig     `json:"logging"`
	Alert       AlertConfig       `json:"alert"`

	// Runtime resolved paths (not serialized)
	BaseDir   string `json:"-"`
	TokenPath string `json:"-"`
	LogPath   string `json:"-"`
}

type BemfaConfig struct {
	Host              string `json:"host"`
	Port              int    `json:"port"`
	UID               string `json:"uid"`
	Topic             string `json:"topic"`
	SubscribeSetTopic bool   `json:"subscribe_set_topic"`
	KeepAliveSec      int    `json:"keepalive_sec"`
}

type JiachaoConfig struct {
	BaseURL               string `json:"base_url"`
	Phone                 string `json:"phone"`
	Password              string `json:"password,omitempty"`
	PasswordMD5           string `json:"password_md5"`
	DeviceID              string `json:"device_id"`
	DType                 string `json:"dtype"`
	SIDOpen               int    `json:"sid_open"`
	SIDClose              int    `json:"sid_close"`
	UUID                  string `json:"uuid"`
	PhoneBrand            string `json:"phone_brand,omitempty"`
	TokenFile             string `json:"token_file"`
	TimeoutSec            int    `json:"timeout_sec"`
	MaxRetries            int    `json:"max_retries"`
	TokenRefreshBeforeSec int64  `json:"token_refresh_before_sec"`
	InsecureSkipVerify    bool   `json:"insecure_skip_verify"`
}

type HealthCheckConfig struct {
	Enabled       bool `json:"enabled"`
	IntervalHours int  `json:"interval_hours"`
}

type LoggingConfig struct {
	File       string `json:"file"`
	MaxSizeMB  int    `json:"max_size_mb"`
	MaxBackups int    `json:"max_backups"`
}

type AlertConfig struct {
	FeishuWebhook           string `json:"feishu_webhook"`
	FeishuSecret            string `json:"feishu_secret"`
	DisconnectAlertAfterSec int    `json:"disconnect_alert_after_sec"`
	CooldownSec             int    `json:"cooldown_sec"`
}

func defaultConfig() Config {
	return Config{
		Bemfa: BemfaConfig{
			Host:              "bemfa.com",
			Port:              9503,
			SubscribeSetTopic: false,
			KeepAliveSec:      60,
		},
		Jiachao: JiachaoConfig{
			BaseURL:               "https://dc02.iotdreamcatcher.net.cn:12443",
			DType:                 "LT",
			SIDOpen:               11,
			SIDClose:              12,
			UUID:                  "bridge001",
			PhoneBrand:            "Android",
			TokenFile:             "token.json",
			TimeoutSec:            8,
			MaxRetries:            2,
			TokenRefreshBeforeSec: 86400,
			InsecureSkipVerify:    true,
		},
		HealthCheck: HealthCheckConfig{
			Enabled:       true,
			IntervalHours: 12,
		},
		Logging: LoggingConfig{
			File:       "bridge.log",
			MaxSizeMB:  2,
			MaxBackups: 3,
		},
		Alert: AlertConfig{
			DisconnectAlertAfterSec: 300,
			CooldownSec:             3600,
		},
	}
}

func defaultConfigPath() string {
	exe, err := os.Executable()
	if err == nil {
		if realExe, rerr := filepath.EvalSymlinks(exe); rerr == nil {
			exe = realExe
		}
		p := filepath.Join(filepath.Dir(exe), "config.json")
		if _, serr := os.Stat(p); serr == nil {
			return p
		}
	}
	return "config.json"
}

func loadConfigRaw(path string) (*Config, error) {
	if path == "" {
		path = defaultConfigPath()
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve config path: %w", err)
	}
	raw, err := os.ReadFile(absPath)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", absPath, err)
	}
	// Strip UTF-8 BOM if present (common on Windows editors)
	raw = []byte(strings.TrimPrefix(string(raw), "\ufeff"))

	cfg := defaultConfig()
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", absPath, err)
	}

	cfg.BaseDir = filepath.Dir(absPath)
	cfg.TokenPath = resolvePath(cfg.BaseDir, cfg.Jiachao.TokenFile)
	cfg.LogPath = resolvePath(cfg.BaseDir, cfg.Logging.File)
	cfg.normalize()
	return &cfg, nil
}

// LoadConfig loads and validates the full configuration required to run the bridge or control a device.
func LoadConfig(path string) (*Config, error) {
	cfg, err := loadConfigRaw(path)
	if err != nil {
		return nil, err
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// LoadConfigForAuth loads configuration requiring only Jiachao login credentials (useful for `devices` / `login`).
func LoadConfigForAuth(path string) (*Config, error) {
	cfg, err := loadConfigRaw(path)
	if err != nil {
		return nil, err
	}
	if err := cfg.validateAuthOnly(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func resolvePath(baseDir, p string) string {
	if p == "" {
		return ""
	}
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(baseDir, p)
}

func md5LowerHex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

func (c *Config) normalize() {
	c.Bemfa.UID = strings.TrimSpace(c.Bemfa.UID)
	c.Bemfa.Topic = strings.TrimSpace(c.Bemfa.Topic)
	c.Jiachao.Phone = strings.TrimSpace(c.Jiachao.Phone)
	c.Jiachao.PasswordMD5 = strings.ToLower(strings.TrimSpace(c.Jiachao.PasswordMD5))
	if c.Jiachao.PasswordMD5 == "" && c.Jiachao.Password != "" {
		c.Jiachao.PasswordMD5 = md5LowerHex(c.Jiachao.Password)
	}
	c.Jiachao.DeviceID = strings.TrimSpace(c.Jiachao.DeviceID)
	if strings.TrimSpace(c.Jiachao.PhoneBrand) == "" {
		c.Jiachao.PhoneBrand = "Android"
	}
	if strings.TrimSpace(c.Jiachao.UUID) == "" {
		c.Jiachao.UUID = "bridge001"
	}
	if c.Bemfa.KeepAliveSec < 15 {
		c.Bemfa.KeepAliveSec = 15
	}
	if c.Jiachao.TimeoutSec <= 0 {
		c.Jiachao.TimeoutSec = 8
	}
	if c.Jiachao.MaxRetries < 0 {
		c.Jiachao.MaxRetries = 0
	}
	if c.Jiachao.TokenRefreshBeforeSec < 300 {
		c.Jiachao.TokenRefreshBeforeSec = 300
	}
	if c.HealthCheck.IntervalHours <= 0 {
		c.HealthCheck.IntervalHours = 12
	}
	if c.Logging.MaxSizeMB <= 0 {
		c.Logging.MaxSizeMB = 2
	}
	if c.Logging.MaxBackups < 1 {
		c.Logging.MaxBackups = 1
	}
	if c.Alert.DisconnectAlertAfterSec <= 0 {
		c.Alert.DisconnectAlertAfterSec = 300
	}
	if c.Alert.CooldownSec <= 0 {
		c.Alert.CooldownSec = 3600
	}
	c.Jiachao.BaseURL = strings.TrimRight(c.Jiachao.BaseURL, "/")
}

func (c *Config) validateAuthOnly() error {
	var missing []string
	if c.Jiachao.Phone == "" {
		missing = append(missing, "jiachao.phone")
	}
	if c.Jiachao.PasswordMD5 == "" {
		missing = append(missing, "jiachao.password 或 jiachao.password_md5")
	}
	if len(missing) > 0 {
		return errors.New("config 缺少必填项: " + strings.Join(missing, ", "))
	}
	return nil
}

func (c *Config) validate() error {
	var missing []string
	if c.Bemfa.UID == "" {
		missing = append(missing, "bemfa.uid")
	}
	if c.Bemfa.Topic == "" {
		missing = append(missing, "bemfa.topic")
	}
	if c.Jiachao.Phone == "" {
		missing = append(missing, "jiachao.phone")
	}
	if c.Jiachao.PasswordMD5 == "" {
		missing = append(missing, "jiachao.password 或 jiachao.password_md5")
	}
	if c.Jiachao.DeviceID == "" {
		missing = append(missing, "jiachao.device_id")
	}
	if len(missing) > 0 {
		return errors.New("config 缺少必填项: " + strings.Join(missing, ", "))
	}
	if c.Bemfa.Port <= 0 || c.Bemfa.Port > 65535 {
		return fmt.Errorf("bemfa.port 无效: %d", c.Bemfa.Port)
	}
	return nil
}

func maskSecret(s string) string {
	if len(s) <= 4 {
		return "***"
	}
	return s[:4] + "..."
}
