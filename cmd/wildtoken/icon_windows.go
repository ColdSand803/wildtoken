//go:build windows

package main

import _ "embed"

// trayIconPNG 是 32x32 的方形图标，上面有一个浅色的 "W"，与 Rust 版运行时画的
// 图标一致。
//
//go:embed assets/tray-icon.png
var trayIconPNG []byte
