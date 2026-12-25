//go:build !windows

package main

// runTray 判断托盘界面是否接管了进程。
//
// 只有 Windows 的命令行版带托盘，与 Rust 版一致；Linux 和 macOS 的是普通的前台
// 服务，不依赖 cgo。macOS 桌面版的菜单栏图标由 internal/desktop 提供，不经过这里。
func runTray() bool { return false }
