package db

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/liguangsheng/wildtoken/internal/apperr"
)

// UpstreamHealthBucketOut 是渠道一小时的流量：尝试了多少请求，失败了多少，以及
// 有耗时记录的行的平均延迟。
type UpstreamHealthBucketOut struct {
	BucketEpoch int64   `json:"bucket_epoch"`
	Total       int64   `json:"total"`
	Errors      int64   `json:"errors"`
	AvgMs       float64 `json:"avg_ms"`
}

// UpstreamHealthOut 汇总一个渠道在最近时间窗内的情况。
//
// SuccessRate 和 AvgMs 概括整个时间窗；Buckets 是按小时的序列，控制台用它画迷你
// 趋势图。SuccessRate 的错误口径与看板相同：没有状态码，或状态码不是 2xx；
// 客户端自己断开的 499 不算。
type UpstreamHealthOut struct {
	UpstreamID  int64                     `json:"upstream_id"`
	Total       int64                     `json:"total"`
	Errors      int64                     `json:"errors"`
	SuccessRate float64                   `json:"success_rate"`
	AvgMs       float64                   `json:"avg_ms"`
	Buckets     []UpstreamHealthBucketOut `json:"buckets"`
}

// UpstreamHealthHistory 给出各渠道最近 hours 小时的逐小时健康状况。整小时偏移的
// 时区读 stats_hourly；其他时区从 request_logs 算，时间窗短，又在 SQL 里分组，
// 开销也不大。
//
// offsetSeconds 是管理员时区相对 UTC 的偏移。小时按它对齐，只有偏移不是整小时的
// 时区才看得出区别：以前 UTC+5:30 看到的 UTC 整点都落在半点上。
func UpstreamHealthHistory(ctx context.Context, database *sql.DB, hours,
	offsetSeconds int64) (map[int64]*UpstreamHealthOut, error) {
	hours = min(max(hours, 1), 24*7)
	cutoff := fmt.Sprintf("-%d hours", hours)

	// 在整小时偏移的时区里，桶就是 stats_hourly 的小时，所以由它给出，日志只补
	// 开头不满一小时的部分。+05:30 时区的一个小时横跨 stats_hourly 的两个小时，
	// 要从日志统计。
	query := `
		SELECT upstream_id,
			((CAST(strftime('%s', created_at) AS INTEGER) + ?) / 3600) * 3600 - ? AS bucket_epoch,
			COUNT(*),
			COALESCE(SUM(CASE WHEN ` + failedRows + ` THEN 1 ELSE 0 END), 0),
			AVG(CASE WHEN duration_ms IS NOT NULL AND duration_ms >= 0 THEN duration_ms END)
		FROM request_logs
		WHERE upstream_id IS NOT NULL AND created_at >= datetime('now', ?)
		GROUP BY upstream_id, bucket_epoch
		ORDER BY bucket_epoch ASC`
	args := []any{offsetSeconds, offsetSeconds, cutoff}
	if offsetSeconds%3600 == 0 {
		source, sourceArgs := statsFacts(statsSpan{start: time.Now().Unix() - hours*3600})
		query = `SELECT upstream_id, ((at + ?) / 3600) * 3600 - ? AS bucket_epoch,
                SUM(attempts), SUM(attempt_errors),
                SUM(attempt_duration_sum) * 1.0 / NULLIF(SUM(attempt_duration_count), 0)
            FROM ` + source + `
            WHERE upstream_id <> 0
            GROUP BY upstream_id, bucket_epoch HAVING SUM(attempts) > 0
            ORDER BY bucket_epoch ASC`
		args = append([]any{offsetSeconds, offsetSeconds}, sourceArgs...)
	}

	rows, err := database.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, apperr.Database(err)
	}
	defer rows.Close()

	out := map[int64]*UpstreamHealthOut{}
	for rows.Next() {
		var upstreamID, epoch, total, errors int64
		var avgMs sql.NullFloat64
		if err := rows.Scan(&upstreamID, &epoch, &total, &errors, &avgMs); err != nil {
			return nil, apperr.Database(err)
		}
		entry, ok := out[upstreamID]
		if !ok {
			entry = &UpstreamHealthOut{UpstreamID: upstreamID, Buckets: []UpstreamHealthBucketOut{}}
			out[upstreamID] = entry
		}
		entry.Total += total
		entry.Errors += errors
		entry.Buckets = append(entry.Buckets, UpstreamHealthBucketOut{
			BucketEpoch: epoch,
			Total:       total,
			Errors:      errors,
			AvgMs:       avgMs.Float64,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Database(err)
	}

	for _, entry := range out {
		if entry.Total > 0 {
			entry.SuccessRate = float64(entry.Total-entry.Errors) / float64(entry.Total)
		}
		// 桶里只有平均值，所以整个时间窗的平均值按各桶的请求数加权，用作控制台
		// 摘要已经够准。
		var weighted, timedRequests float64
		for _, bucket := range entry.Buckets {
			if bucket.AvgMs > 0 {
				weighted += bucket.AvgMs * float64(bucket.Total)
				timedRequests += float64(bucket.Total)
			}
		}
		if timedRequests > 0 {
			entry.AvgMs = weighted / timedRequests
		}
	}
	return out, nil
}
