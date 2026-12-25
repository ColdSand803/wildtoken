//go:build darwin || linux

// Package driver 封装桌面版用到的操作系统功能。
package driver

import (
	"fmt"
	"os"
	"syscall"
)

// Lock 防止两个桌面实例初始化同一个数据库。关闭返回的文件就会释放锁；锁文件本身
// 从不删除。
func Lock(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		file.Close()
		return nil, fmt.Errorf("此数据目录已有 WildToken 实例运行：%w", err)
	}
	return file, nil
}
