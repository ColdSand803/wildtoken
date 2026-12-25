package db

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/liguangsheng/wildtoken/internal/apperr"
)

// UsageTally 按 UTC 小时汇总一批日志行，供 AddUsage 使用。
type UsageTally map[int64]*usageHour

type usageHour struct {
	requests  int64
	errors    int64
	cancelled int64
	tokens    int64
}

// Add 计入一个写于 createdAt 的日志行。失败的口径与概览相同（failedStatus）；499 则
// 计为取消。被重试取代的尝试只加 token，不加请求数：请求由结束它的那一行来计。
func (t UsageTally) Add(createdAt time.Time, status, totalTokens *int32, retried bool) {
	if retried && (totalTokens == nil || *totalTokens == 0) {
		return
	}

	hour := createdAt.Unix() / 3600 * 3600
	sum := t[hour]
	if sum == nil {
		sum = &usageHour{}
		t[hour] = sum
	}

	if !retried {
		sum.requests++
		switch {
		case status != nil && *status == 499:
			sum.cancelled++
		case failedStatus(status):
			sum.errors++
		}
	}
	if totalTokens != nil {
		sum.tokens += int64(*totalTokens)
	}
}

// AddUsage 把汇总累加进 usage_hourly。要在插入这些行的事务里执行，总数才只在
// 它们提交时变。
func AddUsage(ctx context.Context, q Queryer, tally UsageTally) error {
	for hour, sum := range tally {
		if _, err := q.ExecContext(ctx, `INSERT INTO usage_hourly
            (hour_start, requests, errors, cancelled, total_tokens) VALUES (?, ?, ?, ?, ?)
        ON CONFLICT(hour_start) DO UPDATE SET
            requests = requests + excluded.requests,
            errors = errors + excluded.errors,
            cancelled = cancelled + excluded.cancelled,
            total_tokens = total_tokens + excluded.total_tokens`,
			hour, sum.requests, sum.errors, sum.cancelled, sum.tokens); err != nil {
			return apperr.Database(err)
		}
	}
	return nil
}

// DailyUsageOut 是查看者时区里一天的用量。
type DailyUsageOut struct {
	Day         string `json:"day"`
	Requests    int64  `json:"requests"`
	Errors      int64  `json:"errors"`
	Cancelled   int64  `json:"cancelled"`
	TotalTokens int64  `json:"total_tokens"`
}

// DailyUsage 把 since 起的各小时合并成天，日期按 UTC 以东 offset 秒的时区划分，
// 从旧到新。没有请求的日子不列出。
//
// 一个小时算在它起点所在的那天，对整小时偏移的时区完全准确。在 +05:30 这类带半
// 小时的时区，跨午夜的那个小时算在前一天。
func DailyUsage(ctx context.Context, q Queryer, since, offset int64) ([]DailyUsageOut, error) {
	rows, err := q.QueryContext(ctx, `SELECT (hour_start + ?) / 86400 AS day,
           SUM(requests), SUM(errors), SUM(cancelled), SUM(total_tokens)
    FROM usage_hourly WHERE hour_start >= ?
    GROUP BY day ORDER BY day`, offset, since)
	if err != nil {
		return nil, apperr.Database(err)
	}
	defer rows.Close()

	days := []DailyUsageOut{}
	for rows.Next() {
		var day int64
		var out DailyUsageOut
		if err := rows.Scan(&day, &out.Requests, &out.Errors, &out.Cancelled, &out.TotalTokens); err != nil {
			return nil, apperr.Database(err)
		}
		// 第 20396 天是 2025-11-04。
		out.Day = time.Unix(day*86400, 0).UTC().Format("2006-01-02")
		days = append(days, out)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Database(err)
	}
	return days, nil
}

// splitCancelled 给旧的 usage_hourly 加上 cancelled 列，并把原先算作错误的
// 499 移过去。加上这一列就标志着已经移完，所以只跑一次。日志已按保留期清掉的
// 小时，错误数保持原样：没有可以重新统计的依据了。
func splitCancelled(ctx context.Context, database *sql.DB) error {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var exists int64
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM pragma_table_info('usage_hourly') WHERE name = 'cancelled'").
		Scan(&exists); err != nil {
		return err
	}
	if exists != 0 {
		return nil
	}

	for _, statement := range []string{
		"ALTER TABLE usage_hourly ADD COLUMN cancelled INTEGER NOT NULL DEFAULT 0",
		`UPDATE usage_hourly SET cancelled = c.n, errors = MAX(errors - c.n, 0)
        FROM (SELECT CAST(strftime('%s', created_at) AS INTEGER) / 3600 * 3600 AS hour,
                     COUNT(*) AS n
              FROM request_logs WHERE retried = 0 AND ` + cancelledRows + `
              GROUP BY hour) AS c
        WHERE usage_hourly.hour_start = c.hour`,
	} {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("split cancelled from usage_hourly: %w", err)
		}
	}
	return tx.Commit()
}

// ensureUsageHourly 建 usage_hourly 表，并用磁盘上的日志填充，放在一个事务里，
// 填充失败不会留下只统计了一半的表。表已存在就什么都不做，再填一次会把每行重复
// 计入。升级前已清理的日志不在了，不补算。
func ensureUsageHourly(ctx context.Context, database *sql.DB) error {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var exists int64
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'usage_hourly'").
		Scan(&exists); err != nil {
		return err
	}
	if exists != 0 {
		return nil
	}

	for _, statement := range []string{createUsageHourly, backfillUsageHourly} {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("create usage_hourly: %w", err)
		}
	}
	return tx.Commit()
}
