package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/liguangsheng/wildtoken/internal/config"
	"github.com/liguangsheng/wildtoken/internal/db"
)

// backupName 匹配 takeBackup 写出的文件名，例如 wildtoken-20261104-050000.db。
var backupName = regexp.MustCompile(`^wildtoken-(\d{8}-\d{6})\.db$`)

const backupStamp = "20060102-150405"

// runBackupLoop 每天按本地时间 settings.At 备份一次，保留最新的 settings.Keep
// 份。启动时如果最近一天没有备份，过一分钟先补一份：重启不该漏掉一天的备份，
// 反复重启也不该每次都备份。
func runBackupLoop(ctx context.Context, database *sql.DB, settings config.BackupSettings) {
	if settings.Dir == "" {
		slog.Warn("database backups are off: backup.dir is blank")
		return
	}
	hour, minute, err := parseClock(settings.At)
	if err == nil && settings.Keep < 1 {
		err = fmt.Errorf("backup.keep %d is below 1", settings.Keep)
	}
	if err != nil {
		slog.Error("database backups are off", "error", err)
		return
	}

	if newest, ok := newestBackup(settings.Dir); !ok || time.Since(newest) > 24*time.Hour {
		if !sleep(ctx, time.Minute) {
			return
		}
		backupAndLog(ctx, database, settings)
	}
	for sleep(ctx, time.Until(nextBackupAt(time.Now(), hour, minute))) {
		backupAndLog(ctx, database, settings)
	}
}

// BackupNow 备份一次并返回文件路径。`wildtoken backup` 调的就是它，用在迁移之类
// 值得先留个恢复点的操作之前。服务在跑时它会另外打开同一个数据库，SQLite 允许
// 这样做。
func BackupNow(ctx context.Context) (string, error) {
	settings, err := config.Load()
	if err != nil {
		return "", fmt.Errorf("load configuration: %w", err)
	}
	if settings.Backup.Dir == "" {
		return "", errors.New("backup.dir is blank")
	}

	// 路径不存在时直接打开，会在那里建出一个空库。
	path, err := databaseFile(settings.Database)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(path); path == "" || err != nil {
		return "", fmt.Errorf("no database file at %q", path)
	}

	database, err := openDatabase(ctx, settings.Database)
	if err != nil {
		return "", err
	}
	defer database.Close()
	return takeBackup(ctx, database, settings.Backup)
}

func backupAndLog(ctx context.Context, database *sql.DB, settings config.BackupSettings) {
	started := time.Now()
	path, err := takeBackup(ctx, database, settings)
	if err != nil {
		slog.Error("database backup failed", "error", err)
		return
	}
	var size int64
	if info, err := os.Stat(path); err == nil {
		size = info.Size()
	}
	slog.Info("database backed up", "path", path, "bytes", size,
		"took", time.Since(started).Round(time.Millisecond))
}

// takeBackup 写一份备份，并清理超出 settings.Keep 的旧备份。
//
// 先写 .part 文件，副本校验通过才改名；重启或磁盘写满造成的半截备份，不会当成
// 可用的。只在成功后清理：连续失败时要靠以前的备份顶着，不能越清越少。
func takeBackup(ctx context.Context, database *sql.DB, settings config.BackupSettings) (string, error) {
	if err := os.MkdirAll(settings.Dir, 0o700); err != nil {
		return "", err
	}
	removeStaleParts(settings.Dir)

	final := filepath.Join(settings.Dir, "wildtoken-"+time.Now().Format(backupStamp)+".db")
	part := final + ".part"
	if err := db.Backup(ctx, database, part); err != nil {
		os.Remove(part)
		return "", err
	}
	if err := os.Rename(part, final); err != nil {
		os.Remove(part)
		return "", err
	}

	giveToDirOwner(final, settings.Dir)
	pruneBackups(settings.Dir, settings.Keep)
	return final, nil
}

// removeStaleParts 删掉崩溃留下的 .part 文件。不到一小时的不动，那可能是另一个
// 进程正在写的备份。
func removeStaleParts(dir string) {
	parts, _ := filepath.Glob(filepath.Join(dir, "wildtoken-*.db.part"))
	for _, part := range parts {
		if info, err := os.Stat(part); err == nil && time.Since(info.ModTime()) > time.Hour {
			os.Remove(part)
		}
	}
}

// pruneBackups 保留最新的 keep 份备份。文件名里的时间戳是定宽的，按名字排序就是
// 按时间排序；不能用 mtime，复制文件会改写它。
func pruneBackups(dir string, keep int) {
	names := backupNames(dir)
	for _, name := range names[:max(len(names)-keep, 0)] {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			slog.Warn("could not prune a backup", "name", name, "error", err)
			continue
		}
		slog.Info("pruned a backup", "name", name)
	}
}

// backupNames 列出 dir 里的备份，最旧的在前。
func backupNames(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, entry := range entries {
		if entry.Type().IsRegular() && backupName.MatchString(entry.Name()) {
			names = append(names, entry.Name())
		}
	}
	return names
}

func newestBackup(dir string) (time.Time, bool) {
	names := backupNames(dir)
	if len(names) == 0 {
		return time.Time{}, false
	}
	stamp := backupName.FindStringSubmatch(names[len(names)-1])[1]
	taken, err := time.ParseInLocation(backupStamp, stamp, time.Local)
	return taken, err == nil
}

// nextBackupAt 返回 now 之后的第一个 hour:minute，时区与 now 相同。
func nextBackupAt(now time.Time, hour, minute int) time.Time {
	next := time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, now.Location())
	if !next.After(now) {
		next = next.AddDate(0, 0, 1)
	}
	return next
}

func parseClock(value string) (int, int, error) {
	parsed, err := time.Parse("15:04", strings.TrimSpace(value))
	if err != nil {
		return 0, 0, fmt.Errorf("backup.at %q is not HH:MM", value)
	}
	return parsed.Hour(), parsed.Minute(), nil
}

// sleep 等待 d，ctx 先结束时返回 false。
func sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
