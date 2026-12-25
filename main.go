package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"syscall"
	"time"
)

const (
	AppVersion  = "2.1.0"
	ServiceName = "JiachaoLampSvc"
)

func recoverAndLog(log *Logger) {
	if r := recover(); r != nil {
		if log != nil {
			log.Error("发生未捕获 panic: %v\n%s", r, string(debug.Stack()))
		} else {
			fmt.Fprintf(os.Stderr, "panic: %v\n%s\n", r, string(debug.Stack()))
		}
	}
}

func main() {
	if isWindowsService() {
		runAsService()
		return
	}

	var configPath string
	fs := flag.NewFlagSet("jiachao-lamp", flag.ExitOnError)
	fs.StringVar(&configPath, "config", "", "配置文件路径（默认同目录 config.json）")
	fs.Usage = printUsage
	_ = fs.Parse(os.Args[1:])

	args := fs.Args()
	if len(args) == 0 {
		printUsage()
		os.Exit(0)
	}

	cmd := args[0]
	subArgs := args[1:]

	switch cmd {
	case "version":
		fmt.Printf("jiachao-lamp %s (Go Bemfa MQTT bridge)\n", AppVersion)
		return

	case "devices":
		os.Exit(runDevicesCLI(configPath, subArgs))

	case "login":
		cfg, err := LoadConfigForAuth(configPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "加载配置失败: %v\n", err)
			os.Exit(1)
		}
		os.Exit(runCLI("login", cfg))

	case "run":
		cfg, err := LoadConfig(configPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "加载配置失败: %v\n", err)
			os.Exit(1)
		}
		tuneRuntime()
		logger, err := NewLogger(cfg.LogPath, cfg.Logging.MaxSizeMB, cfg.Logging.MaxBackups, os.Stdout)
		if err != nil {
			fmt.Fprintf(os.Stderr, "初始化日志失败: %v\n", err)
			os.Exit(1)
		}
		defer logger.Close()
		defer recoverAndLog(logger)

		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()

		jiachao := NewJiachaoClient(cfg.Jiachao, cfg.TokenPath, logger)
		alerter := NewAlerter(cfg.Alert, logger)
		bridge := NewBridge(cfg, jiachao, logger, alerter)
		bridge.Run(ctx)

	case "on", "off", "status", "healthcheck":
		cfg, err := LoadConfig(configPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "加载配置失败: %v\n", err)
			os.Exit(1)
		}
		os.Exit(runCLI(cmd, cfg))

	default:
		fmt.Fprintf(os.Stderr, "未知命令: %s\n\n", cmd)
		printUsage()
		os.Exit(2)
	}
}

func runDevicesCLI(configPath string, subArgs []string) int {
	dfs := flag.NewFlagSet("devices", flag.ContinueOnError)
	var phone, password, passwordMD5, baseURL string
	dfs.StringVar(&phone, "phone", "", "家超账号手机号（不传则从 config.json 读取）")
	dfs.StringVar(&password, "password", "", "家超明文密码（自动计算小写 MD5）")
	dfs.StringVar(&passwordMD5, "password-md5", "", "家超密码小写 MD5")
	dfs.StringVar(&baseURL, "base-url", "", "可选：覆盖家超接口地址")
	if err := dfs.Parse(subArgs); err != nil {
		return 2
	}

	var cfg *Config
	if strings.TrimSpace(phone) != "" {
		c := defaultConfig()
		c.Jiachao.Phone = phone
		c.Jiachao.Password = password
		c.Jiachao.PasswordMD5 = passwordMD5
		if strings.TrimSpace(baseURL) != "" {
			c.Jiachao.BaseURL = baseURL
		}
		c.normalize()
		if err := c.validateAuthOnly(); err != nil {
			fmt.Fprintf(os.Stderr, "参数不完整: %v\n用法: jiachao-lamp devices --phone <手机号> --password <密码>\n", err)
			return 1
		}
		// Ad-hoc CLI lookup does not persist token.json
		c.TokenPath = ""
		cfg = &c
	} else {
		var err error
		cfg, err = LoadConfigForAuth(configPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "加载配置失败: %v\n提示: 也可直接传参查询，例如:\n  jiachao-lamp devices --phone 13800000000 --password 你的密码\n", err)
			return 1
		}
	}

	logger, _ := NewLogger("", 1, 1, os.Stderr)
	jiachao := NewJiachaoClient(cfg.Jiachao, cfg.TokenPath, logger)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	list, err := jiachao.ListDevices(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "查询设备列表失败: %v\n", err)
		return 1
	}
	if len(list) == 0 {
		fmt.Println("当前账号下未查到设备。")
		return 0
	}

	fmt.Printf("共找到 %d 台设备:\n", len(list))
	for i, d := range list {
		room := d.RoomName
		if room == "" {
			room = "-"
		}
		fmt.Printf("  [%d] 名称=%s  device_id=%s  dtype=%s  房间=%s  权限=%s\n",
			i+1, d.Alias, d.DevIDInt.String(), d.DType, room, d.UserAuth)
	}
	fmt.Println("\n请将目标设备的 device_id（字符串）和 dtype 填入 config.json 的 jiachao 字段。")
	return 0
}

func runCLI(cmd string, cfg *Config) int {
	// CLI subcommands log warnings/errors to stderr without polluting bridge.log
	logger, _ := NewLogger("", 1, 1, os.Stderr)
	jiachao := NewJiachaoClient(cfg.Jiachao, cfg.TokenPath, logger)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	switch cmd {
	case "on":
		res, err := jiachao.TurnOn(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "开灯失败: %v\n", err)
			return 1
		}
		fmt.Printf("HTTP %d (%dms) success=%v: %s\n", res.StatusCode, res.Latency.Milliseconds(), res.Success, res.RawBody)
		if !res.Success {
			return 1
		}
	case "off":
		res, err := jiachao.TurnOff(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "关灯失败: %v\n", err)
			return 1
		}
		fmt.Printf("HTTP %d (%dms) success=%v: %s\n", res.StatusCode, res.Latency.Milliseconds(), res.Success, res.RawBody)
		if !res.Success {
			return 1
		}
	case "login":
		tc, err := jiachao.Login(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "登录失败: %v\n", err)
			return 1
		}
		fmt.Printf("登录成功: token=%s expireAt=%s\n", maskSecret(tc.Token), formatUnix(tc.ExpireAt))
	case "status", "healthcheck":
		res, err := jiachao.HealthCheck(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "自检失败: %v\n", err)
			return 1
		}
		fmt.Printf("状态正常: 设备=%s (devId=%d) token有效期至=%s (剩余 %.1f 天, 本次刷新=%v)\n",
			res.DeviceAlias, res.DevIDInt, formatUnix(res.TokenExpireAt), res.TokenRemain.Hours()/24.0, res.TokenRefreshed)
	}
	return 0
}

func tuneRuntime() {
	runtime.GOMAXPROCS(2)
	debug.SetGCPercent(50)
	debug.SetMemoryLimit(8 << 20)
}

func exeDir() string {
	if exe, err := os.Executable(); err == nil {
		return filepath.Dir(exe)
	}
	return "."
}

func printUsage() {
	fmt.Printf(`家超睡眠灯巴法云桥接服务 v%s

用法:
  jiachao-lamp [--config path] <command>

命令:
  devices      列出当前家超账号下的设备（获取 device_id 和 dtype）
               支持直接传参: jiachao-lamp devices --phone <手机号> --password <密码>
  run          前台运行巴法云桥接（Ctrl+C 优雅退出）
  on           立即开灯
  off          立即关灯
  status       查询设备信息并校验 token 有效期
  healthcheck  同 status（用于脚本检测）
  login        强制重新登录并更新 token.json
  version      打印版本号

注：在 Windows 上作为系统服务 (%s) 启动时无需传子命令。
`, AppVersion, ServiceName)
}
