package db

import (
	"context"
	"database/sql"
	"strings"

	"github.com/liguangsheng/wildtoken/internal/apperr"
)

// Queryer 是 *sql.DB 和 *sql.Tx 里存取函数要用的那部分方法，查询因此在事务内外
// 都能跑。
type Queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// SQLiteTxLock 是驱动连接参数 `_txlock` 的取值，写在服务器拼出的 DSN 里。
//
// 本包的每个事务都要写，有几个还是先读后写。SQLite 默认延迟加锁（deferred）：
// 这样的事务先取得读快照，后面才申请写锁，中间一旦有别人提交，它就以
// SQLITE_BUSY_SNAPSHOT 失败。这个错误靠 busy_timeout 等不过去，因为快照已经
// 过时。在 BEGIN 时就拿写锁，竞态变成了等待，存取函数才能相信自己刚读到的值。
const SQLiteTxLock = "immediate"

func trimSpace(value string) string { return strings.TrimSpace(value) }

// IsUniqueViolation 判断错误是否因违反 UNIQUE 约束而起，调用方会把它换成业务
// 错误：驱动的原话里带着控制台不认识的列名。按错误文本匹配，因为 SQLite 驱动
// 返回的是普通 error，没有专门的类型。
func IsUniqueViolation(err error) bool {
	return err != nil && strings.Contains(strings.ToUpper(err.Error()), "UNIQUE")
}

// execAffectsOne 判断语句是否恰好改了一行。
func execAffectsOne(ctx context.Context, db Queryer, query string, args ...any) (bool, error) {
	result, err := db.ExecContext(ctx, query, args...)
	if err != nil {
		return false, apperr.Database(err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, apperr.Database(err)
	}
	return affected == 1, nil
}

// execAffectsAny 判断语句是否至少改了一行。
func execAffectsAny(ctx context.Context, db Queryer, query string, args ...any) (bool, error) {
	result, err := db.ExecContext(ctx, query, args...)
	if err != nil {
		return false, apperr.Database(err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, apperr.Database(err)
	}
	return affected > 0, nil
}
