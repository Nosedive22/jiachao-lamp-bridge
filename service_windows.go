//go:build windows

package main

import (
	"context"
	"flag"
	"io"
	"os"
	"time"

	"golang.org/x/sys/windows/svc"
)

type windowsService struct {
	cfg *Config
	log *Logger
}

func isWindowsService() bool {
	isSvc, err := svc.IsWindowsService()
	return err == nil && isSvc
}

func (s *windowsService) Execute(args []string, r <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	const accepted = svc.AcceptStop | svc.AcceptShutdown
	status <- svc.Status{State: svc.StartPending}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	jiachao := NewJiachaoClient(s.cfg.Jiachao, s.cfg.TokenPath, s.log)
	alerter := NewAlerter(s.cfg.Alert, s.log)
	bridge := NewBridge(s.cfg, jiachao, s.log, alerter)

	done := make(chan struct{})
	go func() {
		defer close(done)
		defer recoverAndLog(s.log)
		bridge.Run(ctx)
	}()

	status <- svc.Status{State: svc.Running, Accepts: accepted}

	for {
		select {
		case c := <-r:
			switch c.Cmd {
			case svc.Interrogate:
				status <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				s.log.Info("收到 Windows 服务停止信号 (%v)", c.Cmd)
				status <- svc.Status{State: svc.StopPending}
				cancel()
				select {
				case <-done:
				case <-time.After(10 * time.Second):
					s.log.Warn("等待桥接停止超时，强制退出")
				}
				return false, 0
			}
		case <-done:
			return false, 0
		}
	}
}

func runAsService() {
	tuneRuntime()
	// Parse optional --config flag passed by SCM ImagePath
	var configPath string
	fs := flag.NewFlagSet("svc", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&configPath, "config", "", "")
	_ = fs.Parse(os.Args[1:])

	cfg, err := LoadConfig(configPath)
	if err != nil {
		// Try writing boot error next to executable so failures are never silent
		if fallbackLog, lerr := NewLogger(resolvePath(exeDir(), "bridge.log"), 2, 3, nil); lerr == nil {
			fallbackLog.Error("服务启动加载配置失败: %v", err)
			_ = fallbackLog.Close()
		}
		os.Exit(1)
	}

	logger, err := NewLogger(cfg.LogPath, cfg.Logging.MaxSizeMB, cfg.Logging.MaxBackups, nil)
	if err != nil {
		os.Exit(1)
	}
	defer logger.Close()
	defer recoverAndLog(logger)

	if err := svc.Run(ServiceName, &windowsService{cfg: cfg, log: logger}); err != nil {
		logger.Error("Windows 服务运行异常: %v", err)
		os.Exit(1)
	}
}
