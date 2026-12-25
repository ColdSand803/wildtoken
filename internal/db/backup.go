package db

import (
	"context"
	"database/sql"
	"fmt"
	"os"
)

// Backup 把数据库的一致副本写到 path，不含日志正文。
//
// VACUUM INTO 从同一个快照读，服务可以照常写入；写出的副本没有空闲页，删掉的
// 内容不会带过去，例如启用加密之前的明文 Key。正文随后从副本里清掉，做法和按
// 保留条数清理时一样，标为已清：正文只是滚动的排障窗口，留着的话，每份备份都
// 成了日志归档。
//
// 副本是单个自足的文件，journal 模式为 DELETE：恢复时放到数据库原来的位置即可。
func Backup(ctx context.Context, database *sql.DB, path string) error {
	// 先建一个空文件，只有属主能访问。VACUUM INTO 会保留空文件的权限，而副本里
	// 有全部加密后的凭证和管理员凭证。
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	file.Close()

	if err := vacuum(ctx, database, "VACUUM INTO ?", path); err != nil {
		return fmt.Errorf("copy the database: %w", err)
	}

	copied, err := sql.Open("sqlite", path)
	if err != nil {
		return err
	}
	defer copied.Close()
	copied.SetMaxOpenConns(1)

	for _, statement := range []string{
		"PRAGMA journal_mode = DELETE",
		"UPDATE request_log_snapshots SET bodies_cleared = 1",
		"DELETE FROM request_log_bodies",
		"DELETE FROM log_chunks",
		"VACUUM",
	} {
		if _, err := copied.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("strip log bodies from the copy: %w", err)
		}
	}

	var check string
	if err := copied.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&check); err != nil {
		return err
	}
	if check != "ok" {
		return fmt.Errorf("the copy fails its integrity check: %s", check)
	}
	return copied.Close()
}
