// Command wildtoken 运行 WildToken 网关。
//
// Linux 和 macOS 的 CLI 版在前台运行。macOS 桌面版从应用程序包启动，Windows
// 默认进系统托盘。
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"

	"github.com/liguangsheng/wildtoken/internal/app"
)

// defaultGCPercent 把 Go 默认的堆余量减半。网关产生的垃圾主要是请求和响应正文：
// 设为 100 时，堆约为存活正文的两倍，8 个 22 MiB 的上传并发时峰值 714 MiB；设为
// 50 时峰值 471 MiB，CPU 开销相同。100 个小流并发时，GC 占用的 CPU 多约十分
// 之一，内存少五分之一。环境变量 GOGC 仍然优先。
const defaultGCPercent = 50

func main() {
	if _, set := os.LookupEnv("GOGC"); !set {
		debug.SetGCPercent(defaultGCPercent)
	}
	if handled, code := desktopMain(); handled {
		os.Exit(code)
	}
	// `wildtoken backup` 做一次备份就退出，正在运行的服务不用停。
	if len(os.Args) > 1 && os.Args[1] == "backup" {
		os.Exit(runBackup())
	}
	if runTray() {
		return
	}
	os.Exit(runServer(false))
}

func runBackup() int {
	initLogging(false)
	path, err := app.BackupNow(context.Background())
	if err != nil {
		slog.Error("backup failed", "error", err)
		return 1
	}
	slog.Info("backup written", "path", path)
	return 0
}

// runServer 启动网关，一直阻塞到它停止，返回进程退出码。
func runServer(logToFile bool) int {
	initLogging(logToFile)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	server, err := app.New(ctx)
	if err != nil {
		slog.Error("WildToken failed to start", "error", err)
		return 1
	}

	if err := server.Serve(ctx); err != nil {
		slog.Error("WildToken exited with error", "error", err)
		return 1
	}
	return 0
}

// initLogging 把日志写到标准输出；没有终端时写到 wildtoken.log。
func initLogging(logToFile bool) {
	level := slog.LevelInfo
	if value := os.Getenv("WILDTOKEN_LOG"); value != "" {
		if err := level.UnmarshalText([]byte(value)); err != nil {
			level = slog.LevelInfo
		}
	}
	options := &slog.HandlerOptions{Level: level}

	if !logToFile {
		slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, options)))
		return
	}

	file, err := os.OpenFile("wildtoken.log", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		// 退回标准输出；没有终端时，写到那里的内容可能会丢掉。
		slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, options)))
		slog.Error("failed to open wildtoken.log; falling back to stdout", "error", err)
		return
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(file, options)))
}
