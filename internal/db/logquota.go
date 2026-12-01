package db

import (
	"context"
	"database/sql"
	"math"

	"github.com/liguangsheng/wildtoken/internal/apperr"
)

// AddLogTokenUsage applies the positive deltas in the log transaction. Cap
// before adding so SQLite cannot promote an overflowing INTEGER to REAL.
func AddLogTokenUsage(ctx context.Context, tx *sql.Tx, totals map[int64]int64) error {
	if len(totals) == 1 {
		for id, used := range totals {
			_, err := tx.ExecContext(ctx,
				"UPDATE api_tokens SET used_tokens = MIN(used_tokens, ?) + ? WHERE id = ?",
				math.MaxInt64-used, used, id)
			if err != nil {
				return apperr.Database(err)
			}
		}
		return nil
	}
	args := make([]any, 0, 2*min(len(totals), lookupBatchSize)+1)
	flush := func() error {
		rows := len(args) / 2
		_, err := tx.ExecContext(ctx, "WITH delta(id, used) AS (VALUES "+valuesRows(2, rows)+`)
        UPDATE api_tokens SET used_tokens = MIN(api_tokens.used_tokens, ? - delta.used) + delta.used
        FROM delta WHERE api_tokens.id = delta.id`, append(args, int64(math.MaxInt64))...)
		if err != nil {
			return apperr.Database(err)
		}
		args = args[:0]
		return nil
	}
	for id, used := range totals {
		args = append(args, id, used)
		if len(args) == 2*lookupBatchSize {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	if len(args) != 0 {
		return flush()
	}
	return nil
}
