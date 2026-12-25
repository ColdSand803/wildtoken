//go:build !windows

package main

// runTray 判断托盘界面是否接管了进程。
//
// 只有 Windows 带托盘，与 Rust 版一致：Linux 和 macOS 是普通的前台服务，各目标
// 平台也因此都不依赖 cgo。
func runTray() bool { return false }
