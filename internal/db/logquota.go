package db

import (
	"context"
	"database/sql"

	"github.com/liguangsheng/wildtoken/internal/apperr"
)

// LogQuotaKey identifies usage owed to one token in one quota period.
type LogQuotaKey struct {
	TokenID int64
	Period  string
}

// AddLogTokenUsage applies the positive per-period deltas in the log
// transaction. Each token-period pair is applied once through ApplyTokenUsage,
// preserving period rollover semantics and integer saturation.
func AddLogTokenUsage(ctx context.Context, tx *sql.Tx, totals map[LogQuotaKey]int64) error {
	for key, used := range totals {
		if used <= 0 {
			continue
		}
		if err := ApplyTokenUsage(ctx, tx, key.TokenID, used, key.Period); err != nil {
			return apperr.Database(err)
		}
	}
	return nil
}
