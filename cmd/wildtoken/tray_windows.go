//go:build windows

package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"

	"fyne.io/systray"

	"github.com/liguangsheng/wildtoken/internal/app"
)

// runTray 启动托盘界面，HTTP 服务在后台运行；管理员要求按普通命令行服务运行时除外。
//
// 返回值表示进程是否已由它接管；为 false 时，main 应继续走普通的服务启动路径。
func runTray() bool {
	if forceServerMode() {
		// windowsgui 子系统下没有终端，日志写到文件。
		os.Exit(runServer(true))
	}

	initLogging(true)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	server, err := app.New(ctx)
	if err != nil {
		slog.Error("WildToken failed to start", "error", err)
		os.Exit(1)
	}
	ready := server.Ready

	var serverDone sync.WaitGroup
	serverDone.Add(1)
	go func() {
		defer serverDone.Done()
		if err := server.Serve(ctx); err != nil {
			slog.Error("WildToken server failed", "error", err)
		}
	}()

	systray.Run(func() {
		systray.SetIcon(trayIconPNG)
		systray.SetTitle("WildToken")
		systray.SetTooltip(fmt.Sprintf("WildToken :%d", ready.Port))

		openItem := systray.AddMenuItem("打开管理后台", "")
		quitItem := systray.AddMenuItem("退出", "")

		slog.Info("WildToken tray ready", "port", ready.Port, "admin_url", ready.AdminURL)

		go func() {
			for {
				select {
				case <-openItem.ClickedCh:
					openAdmin(ready.AdminURL)
				case <-quitItem.ClickedCh:
					slog.Info("quit requested from tray")
					systray.Quit()
					return
				}
			}
		}()
	}, func() {
		cancel()
		serverDone.Wait()
	})

	return true
}

// forceServerMode 判断 Windows 上是否跳过托盘、只跑普通的 HTTP 服务，CI、Docker
// 和调试需要这样。
func forceServerMode() bool {
	for _, argument := range os.Args[1:] {
		if argument == "--no-tray" || argument == "--console" {
			return true
		}
	}
	return envFlagTrue("WILDTOKEN_NO_TRAY") || envFlagTrue("WILDTOKEN_CONSOLE")
}

func envFlagTrue(name string) bool {
	value := strings.TrimSpace(os.Getenv(name))
	return value == "1" || strings.EqualFold(value, "true") || strings.EqualFold(value, "yes")
}

func openAdmin(adminURL string) {
	// 用 rundll32 打开，避开 cmd /c start 对 URL 套用的 shell 引号规则。
	command := exec.Command("rundll32", "url.dll,FileProtocolHandler", adminURL)
	if err := command.Start(); err != nil {
		slog.Error("failed to open admin URL in browser", "admin_url", adminURL, "error", err)
	}
}
