package imagestore

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// cleanupInterval 是执行容量上限的间隔。一个请求带来几 MiB 的图片，隔五分钟目录
// 也超不出多少。
const cleanupInterval = 5 * time.Minute

// cleanupStartupDelay 让第一次扫描避开启动时最忙的时刻。
const cleanupStartupDelay = 30 * time.Second

// storedName 按相对目录的路径匹配 save 写出的文件，包括崩溃留下的临时文件。清理
// 只统计和删除这些：目录由管理员配置，以前指向同时放着数据库的目录时，上限设为
// 0 会把数据库连同图片一起删掉。
var storedName = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}/[0-9a-f]{32}\.(png|jpg|webp|gif|bin)(\.tmp)?$`)

// servedName 同 storedName，但不含临时文件。
var servedName = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}/[0-9a-f]{32}\.(png|jpg|webp|gif|bin)$`)

// dayName 匹配 save 创建的日期目录。
var dayName = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

type storedFile struct {
	path    string
	size    int64
	modTime time.Time
}

// Enforce 从最旧的文件开始删，直到目录不超过 maxBytes。上限为 0 时清空。返回
// 删掉的文件数和字节数。
func (s *Store) Enforce(maxBytes int64) (int, int64, error) {
	if s == nil || s.dir == "" {
		return 0, 0, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var files []storedFile
	var total int64
	err := filepath.WalkDir(s.dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			// 目录不存在，只说明还没有存过图片。
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		relative, err := filepath.Rel(s.dir, path)
		if err != nil {
			return nil
		}
		relative = filepath.ToSlash(relative)
		if entry.IsDir() {
			// 只有根目录和它下面的日期目录里有 save 写的东西。
			if relative != "." && !dayName.MatchString(relative) {
				return fs.SkipDir
			}
			return nil
		}
		if !storedName.MatchString(relative) {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return nil
		}
		files = append(files, storedFile{path: path, size: info.Size(), modTime: info.ModTime()})
		total += info.Size()
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	if total <= maxBytes {
		return 0, 0, nil
	}

	// 最旧的在前；时间相同就按名称排，保证顺序稳定。
	sort.Slice(files, func(i, j int) bool {
		if !files[i].modTime.Equal(files[j].modTime) {
			return files[i].modTime.Before(files[j].modTime)
		}
		return files[i].path < files[j].path
	})

	removed, freed := 0, int64(0)
	for _, file := range files {
		if total <= maxBytes {
			break
		}
		if err := os.Remove(file.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("could not delete an old image", "path", file.path, "error", err)
			continue
		}
		total -= file.size
		freed += file.size
		removed++
	}

	s.removeEmptyDays()
	return removed, freed, nil
}

// removeEmptyDays 删除清理后空掉的日期目录。调用方持有 s.mu，所以不会有 save
// 正在往里写。
func (s *Store) removeEmptyDays() {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() || !dayName.MatchString(entry.Name()) {
			continue
		}
		folder := filepath.Join(s.dir, entry.Name())
		if children, err := os.ReadDir(folder); err == nil && len(children) == 0 {
			os.Remove(folder)
		}
	}
}

// RunCleanupLoop 定期执行容量上限，直到 ctx 结束。maxBytes 每轮都重新读，改了
// 设置不用重启就生效。
func RunCleanupLoop(ctx context.Context, store *Store, maxBytes func() int64) {
	if store == nil || store.dir == "" {
		return
	}

	timer := time.NewTimer(cleanupStartupDelay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}

		removed, freed, err := store.Enforce(maxBytes())
		switch {
		case err != nil:
			slog.Warn("image cleanup failed", "error", err)
		case removed > 0:
			slog.Info("image cleanup removed old files", "files", removed, "bytes", freed)
		}
		timer.Reset(cleanupInterval)
	}
}

// Handler 对外提供已存的图片。拒绝列出目录：调用方看不到彼此的图片，全靠文件名随机。
//
// 只认 save 写出的文件名。以前目录里的其他文件，谁报出名字就给谁，数据库若在
// 同一目录也不例外。
func (s *Store) Handler() http.Handler {
	files := http.FileServer(http.Dir(s.Dir()))
	return http.StripPrefix(strings.TrimSuffix(URLPrefix, "/"), http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			if s == nil || s.dir == "" || !servedName.MatchString(strings.TrimPrefix(r.URL.Path, "/")) {
				http.NotFound(w, r)
				return
			}
			// 文件写好后不再变化，文件名就是它的版本。
			w.Header().Set("cache-control", "public, max-age=31536000, immutable")
			w.Header().Set("x-content-type-options", "nosniff")
			// 类型在这里指定，不靠嗅探。镜像里没有 mime 表，装着 HTML 的 .bin
			// 曾以 text/html 从控制台的源发出，里面的脚本能读到管理员令牌。万一
			// 还有脚本能运行，sandbox 也会把它隔离在那个源之外。
			w.Header().Set("content-security-policy", "sandbox")
			contentType, known := servedTypes[path.Ext(r.URL.Path)]
			if !known {
				contentType = "application/octet-stream"
				w.Header().Set("content-disposition", "attachment")
			}
			w.Header().Set("content-type", contentType)
			files.ServeHTTP(w, r)
		}))
}

// servedTypes 是 save 能按文件签名认出的格式。
var servedTypes = map[string]string{
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".webp": "image/webp",
	".gif":  "image/gif",
}
