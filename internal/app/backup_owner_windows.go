//go:build windows

package app

// giveToDirOwner 在 Windows 上什么都不做：那里没有属主可交。
func giveToDirOwner(path, dir string) {}
