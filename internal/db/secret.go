package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/liguangsheng/wildtoken/internal/secret"
)

// secrets 在凭证写入数据库时加密，读出时解密。凭证存在哪些列，见 secretColumns。
// 为 nil 时原样存，只有测试依赖这一点：服务开始处理请求前就会装好加密器。
var secrets atomic.Pointer[secret.Cipher]

// UseSecrets 装入加密器，所有凭证的读写都经过它。
func UseSecrets(c *secret.Cipher) { secrets.Store(c) }

// errSecretUnreadable 在读到现有密钥都解不开的凭证时返回。启动时已验证存着的
// 凭证都能解开，只有绕过服务写进来的值才会走到这里。
var errSecretUnreadable = errors.New("a stored credential does not open with the configured key")

func sealSecret(plain string) (string, error) {
	c := secrets.Load()
	if c == nil {
		return plain, nil
	}
	return c.Seal(plain)
}

// openSecret 读取存着的凭证。加密上线前存的明文原样返回，等启动时再加密。
func openSecret(stored string) (string, error) {
	if !secret.IsSealed(stored) {
		return stored, nil
	}
	c := secrets.Load()
	if c == nil {
		return "", errSecretUnreadable
	}
	plain, err := c.Open(stored)
	if err != nil {
		return "", errSecretUnreadable
	}
	return plain, nil
}

// secretColumns 是存放凭证的各列。
var secretColumns = []struct{ table, column string }{
	{"upstreams", "api_key"},
	{"upstream_keys", "api_key"},
	{"api_tokens", "token_plain"},
	{"upstreams", "extra_headers"},
}

// storedSecret 是一条凭证，值与库里存的一样。
type storedSecret struct {
	table, column string
	id            int64
	value         string
}

func loadStoredSecrets(ctx context.Context, db Queryer) ([]storedSecret, error) {
	var stored []storedSecret
	for _, c := range secretColumns {
		rows, err := db.QueryContext(ctx, fmt.Sprintf(
			"SELECT id, %[2]s FROM %[1]s WHERE %[2]s IS NOT NULL AND %[2]s <> ''", c.table, c.column))
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			s := storedSecret{table: c.table, column: c.column}
			if err := rows.Scan(&s.id, &s.value); err != nil {
				rows.Close()
				return nil, err
			}
			if s.column == "extra_headers" && !secret.IsSealed(s.value) && !hasHeaderSecrets(s.value) {
				continue
			}
			stored = append(stored, s)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return stored, nil
}

// HasSealedSecrets 判断库里是否有已加密的凭证，新生成的密钥解不开它们。
func HasSealedSecrets(ctx context.Context, db *sql.DB) (bool, error) {
	stored, err := loadStoredSecrets(ctx, db)
	if err != nil {
		return false, err
	}
	for _, s := range stored {
		if secret.IsSealed(s.value) {
			return true, nil
		}
	}
	return false, nil
}

// SealReport 统计 SealSecrets 改写的条数。
type SealReport struct {
	// Sealed 是加密上线前存的明文条数。
	Sealed int
	// Resealed 是只有之前的密钥才能解开的条数。
	Resealed int
}

// SealSecrets 让存着的凭证全部改用 key 加密，包括加密上线前存的明文，以及用
// previous 加密的值。ENCRYPTION_KEY 取代密钥文件之后，previous 就是密钥文件里的
// 那把。previous 可以为 nil。
//
// 只有每个已加密的值都能用两者之一解开，才会写入，所以密钥配错不会让存着的内容
// 再也解不开。
func SealSecrets(ctx context.Context, db *sql.DB, key, previous *secret.Cipher) (SealReport, error) {
	stored, err := loadStoredSecrets(ctx, db)
	if err != nil {
		return SealReport{}, err
	}

	type rewrite struct {
		storedSecret
		plain string
	}
	var report SealReport
	var rewrites []rewrite
	unreadable := 0
	for _, s := range stored {
		switch {
		case !secret.IsSealed(s.value):
			rewrites = append(rewrites, rewrite{s, s.value})
			report.Sealed++
			continue
		case opens(key, s.value):
			continue
		}
		if plain, err := previousOpen(previous, s.value); err == nil {
			rewrites = append(rewrites, rewrite{s, plain})
			report.Resealed++
			continue
		}
		unreadable++
	}
	if unreadable > 0 {
		return SealReport{}, fmt.Errorf("%d of %d stored credentials do not open with the configured key",
			unreadable, len(stored))
	}
	if len(rewrites) == 0 {
		return report, nil
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return SealReport{}, err
	}
	defer tx.Rollback()
	for _, r := range rewrites {
		sealed, err := key.Seal(r.plain)
		if err != nil {
			return SealReport{}, err
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("UPDATE %s SET %s = ? WHERE id = ?", r.table, r.column),
			sealed, r.id); err != nil {
			return SealReport{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return SealReport{}, err
	}

	if report.Sealed > 0 {
		scrubPlaintext(ctx, db)
	}
	return report, nil
}

// scrubPlaintext 重写数据库文件，让加密上线前的明文从磁盘字节里消失，而不只是从
// 列里消失。
//
// UPDATE 会把旧字节留在空闲空间和 WAL 里：120 个渠道的 Key，磁盘上还能找到
// 33 个，开了 secure_delete 也还有 25 个。VACUUM 会重新写出每一页。它只跑一次，
// 需要约等于数据库大小的空闲空间，失败了也只是旧副本还留在原处。
func scrubPlaintext(ctx context.Context, db *sql.DB) {
	started := time.Now()
	if err := vacuum(ctx, db, "VACUUM"); err != nil {
		slog.Warn("could not vacuum plaintext credentials out of free space", "error", err)
		return
	}

	// VACUUM 换下来的页会留在 WAL 里，直到 WAL 截断。
	var busy, frames, done int
	if err := db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").
		Scan(&busy, &frames, &done); err != nil || busy != 0 {
		slog.Warn("could not truncate the WAL after vacuuming", "busy", busy, "error", err)
	}
	slog.Info("vacuumed plaintext credentials out of the database file",
		"took", time.Since(started).Round(time.Millisecond))
}

func opens(key *secret.Cipher, stored string) bool {
	_, err := key.Open(stored)
	return err == nil
}

func previousOpen(previous *secret.Cipher, stored string) (string, error) {
	if previous == nil {
		return "", secret.ErrWrongKey
	}
	return previous.Open(stored)
}
