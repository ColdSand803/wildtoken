package db

import (
	"context"
	"database/sql"
	"time"

	"github.com/liguangsheng/wildtoken/internal/apperr"
	"github.com/liguangsheng/wildtoken/internal/models"
)

// slowDBOperationThreshold 是慢操作的门槛：语句跑到这么久，运行指标就把它计为
// 慢操作。
const slowDBOperationThreshold = time.Second

// QueryTokenUsage 汇总一个窗口：整小时读 stats_hourly，两端不足一小时的部分读
// 日志。自定义边界是 UTC 时间戳，构成半开区间 [startAt, endAt)。
//
// 请求数不含被重试取代的尝试；token 照算，因为那次尝试确实花掉了。
func QueryTokenUsage(ctx context.Context, database *sql.DB, window LogTopWindow,
	startAt, endAt string) (models.TokenUsageWindowOut, error) {
	span, err := resolveStatsSpan(window, startAt, endAt, time.Now())
	if err != nil {
		return models.TokenUsageWindowOut{}, err
	}
	totals, err := queryStatsTotals(ctx, database, span)
	if err != nil {
		return models.TokenUsageWindowOut{}, err
	}
	return models.TokenUsageWindowOut{
		TotalTokens:        totals.totalTokens,
		PromptTokens:       totals.promptTokens,
		PromptCachedTokens: totals.promptCached,
		RequestCount:       totals.tokenRequests,
		AllRequestCount:    totals.requests,
	}, nil
}

// TokenUsageWindows 给出看板的五个标准窗口。todayStart 是管理员的零点，用 UTC
// 时间戳表示；留空则用服务器的零点。
//
// 读的是 stats_hourly，行数只随小时、渠道和模型增长，不随请求数增长，所以用到时
// 现读。原先的缓存每分钟从日志重建一次，180 天的流量下每次要 1.9 秒。
func TokenUsageWindows(ctx context.Context, database *sql.DB,
	todayStart string) (models.TokenUsageStatsOut, error) {
	var out models.TokenUsageStatsOut
	for _, window := range []struct {
		kind LogTopWindow
		into *models.TokenUsageWindowOut
	}{
		{LogTopWindowToday, &out.Today},
		{LogTopWindowOneDay, &out.OneDay},
		{LogTopWindowSevenDays, &out.SevenDays},
		{LogTopWindowThirtyDays, &out.ThirtyDays},
		{LogTopWindowAll, &out.AllTime},
	} {
		usage, err := QueryTokenUsage(ctx, database, window.kind, todayStart, "")
		if err != nil {
			return out, err
		}
		*window.into = usage
	}
	return out, nil
}

// LogCounts 返回日志共有多少行、最近 24 小时来了多少行：数的是行，包括各次尝试，
// 与设置页的标注一致。
func LogCounts(ctx context.Context, database *sql.DB) (total, lastDay int64, err error) {
	err = database.QueryRowContext(ctx, `SELECT
            (SELECT COUNT(*) FROM request_logs),
            (SELECT COUNT(*) FROM request_logs WHERE created_at >= datetime('now', '-1 day'))`).
		Scan(&total, &lastDay)
	if err != nil {
		return 0, 0, apperr.Database(err)
	}
	return total, lastDay, nil
}

// localDayStartUnixSeconds 是服务器本地时区的零点。「今天」一般从调用方算好的
// 管理员零点开始，没给时才用它。
func localDayStartUnixSeconds(now time.Time) int64 {
	local := now.Local()
	dayStart := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, local.Location())
	return dayStart.Unix()
}

// RecentOneMinuteLogCount 统计刚过去的 60 秒内成功（2xx）的请求日志，窗口严格按
// 60 秒算。只有 2xx 响应计入 RPM，与日志页显示的速率一致。
func RecentOneMinuteLogCount(ctx context.Context, database *sql.DB) (int64, error) {
	var count int64
	err := database.QueryRowContext(ctx, `SELECT COUNT(*) FROM request_logs
           WHERE created_at >= datetime('now', '-60 seconds')
             AND status_code >= 200 AND status_code < 300`).Scan(&count)
	if err != nil {
		return 0, apperr.Database(err)
	}
	return count, nil
}

// RecentLogRate 是刚过去的 60 秒内成功请求的数量和 token 总数，窗口严格按 60 秒算。
type RecentLogRate struct {
	RequestCount int64
	TotalTokens  int64
}

func RecentOneMinuteLogRate(ctx context.Context, database *sql.DB) (RecentLogRate, error) {
	var rate RecentLogRate
	err := database.QueryRowContext(ctx, `SELECT
               COUNT(*) AS request_count,
               COALESCE(SUM(total_tokens), 0) AS total_tokens
           FROM request_logs
           WHERE created_at >= datetime('now', '-60 seconds')
             AND status_code >= 200 AND status_code < 300`).
		Scan(&rate.RequestCount, &rate.TotalTokens)
	if err != nil {
		return rate, apperr.Database(err)
	}
	return rate, nil
}

// RecentLogRateBuckets 用已提交的日志初始化实时窗口，包含 cutoff 那一秒。
// 写入器的窗口用的是同一个时间戳。
func RecentLogRateBuckets(ctx context.Context, database *sql.DB, cutoff time.Time) (map[int64]RecentLogRate, error) {
	rows, err := database.QueryContext(ctx, `SELECT unixepoch(created_at), COUNT(*), COALESCE(SUM(total_tokens), 0)
          FROM request_logs
          WHERE created_at >= ? AND status_code >= 200 AND status_code < 300
          GROUP BY created_at`, cutoff.UTC().Format(models.TimestampFormat))
	if err != nil {
		return nil, apperr.Database(err)
	}
	defer rows.Close()

	buckets := make(map[int64]RecentLogRate)
	for rows.Next() {
		var second int64
		var rate RecentLogRate
		if err := rows.Scan(&second, &rate.RequestCount, &rate.TotalTokens); err != nil {
			return nil, apperr.Database(err)
		}
		buckets[second] = rate
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Database(err)
	}
	return buckets, nil
}
