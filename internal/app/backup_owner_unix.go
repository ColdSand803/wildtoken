//go:build !windows

package app

import (
	"log/slog"
	"os"
	"syscall"
)

// giveToDirOwner 把备份交给所在目录的属主。Docker 里服务以 root 运行，备份写在宿
// 主机目录里，如果仍归 root 且只有属主能访问，宿主机的用户就既读不了也清理不了。
func giveToDirOwner(path, dir string) {
	info, err := os.Stat(dir)
	if err != nil {
		return
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return
	}
	if err := os.Chown(path, int(owner.Uid), int(owner.Gid)); err != nil {
		slog.Warn("could not give a backup to its directory's owner", "path", path, "error", err)
	}
}
