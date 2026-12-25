package db

import (
	"context"
	"database/sql"
	"math"
	"slices"
	"strings"
	"time"
)

// LogOverviewOut 是按所选范围汇总的数据，供看板的 KPI 卡片、状态分布和延迟趋势
// 使用。一次请求取代了原先由前端对「最近加载的约 200 条日志」做的计算，那样
// 得到的数字，含义会随流量漂移。
type LogOverviewOut struct {
	Range         string `json:"range"`
	RangeLabel    string `json:"range_label"`
	TotalRequests int64  `json:"total_requests"`
	// PreviousTotal 是上一个同长周期的请求总数，给增长率当基数。今天对比
	// 昨天同时段；固定窗口对比再往前一个窗口；自定义对比等长的前置区间；
	// "全部"没有上一周期，字段为 null。
	PreviousTotal *int64 `json:"previous_total"`
	// PreviousStatus 是上一同长周期的分类计数，给状态分布图例的环比用。
	PreviousStatus *StatusCounts `json:"previous_status"`
	ErrorRequests  int64         `json:"error_requests"`
	Status2xx      int64         `json:"status_2xx"`
	// Status4xx 不含 499，那些由 StatusCancelled 统计：客户端挂断不等于请求失败。
	Status4xx       int64   `json:"status_4xx"`
	Status5xx       int64   `json:"status_5xx"`
	StatusCancelled int64   `json:"status_cancelled"`
	StatusOther     int64   `json:"status_other"`
	DurationCount   int64   `json:"duration_count"`
	AvgDurationMs   float64 `json:"avg_duration_ms"`
	MinDurationMs   int64   `json:"min_duration_ms"`
	MaxDurationMs   int64   `json:"max_duration_ms"`
	// P50/P95/P99 是全窗口耗时的最近秩分位数。均值会被一条慢请求拉高，
	// 分位数区分"普遍变慢"和"偶发超时"。无有效耗时时为 null。
	P50DurationMs *float64           `json:"p50_duration_ms"`
	P95DurationMs *float64           `json:"p95_duration_ms"`
	P99DurationMs *float64           `json:"p99_duration_ms"`
	BucketSeconds int64              `json:"bucket_seconds"`
	LatencySeries []LatencyBucketOut `json:"latency_series"`
	// RequestSeries 按同一套分桶统计全部请求（不过滤耗时），是请求量趋势的
	// 数据源——LatencySeries 里的 count 只数有耗时的行，当请求量用会偏低。
	RequestSeries []RequestBucketOut `json:"request_series"`
}

// LatencyBucketOut 是延迟趋势的一个时间桶。
type LatencyBucketOut struct {
	BucketEpoch int64   `json:"bucket_epoch"`
	AvgMs       float64 `json:"avg_ms"`
	Count       int64   `json:"count"`
	// P50Ms/P95Ms/P99Ms 是桶内耗时的最近秩（nearest-rank）分位数。耗时太多（见
	// maxQuantileDurations）或这一桶的日志已清理时算不出来，JSON 里就没有这几个键。
	P50Ms *float64 `json:"p50_ms,omitempty"`
	P95Ms *float64 `json:"p95_ms,omitempty"`
	P99Ms *float64 `json:"p99_ms,omitempty"`
}

// RequestBucketOut 是请求量趋势的一个时间桶。Errors 供状态卡的错误时间细带使用：
// 看失败集中在哪些桶，而不只是总共有多少。
type RequestBucketOut struct {
	BucketEpoch int64 `json:"bucket_epoch"`
	Count       int64 `json:"count"`
	Errors      int64 `json:"errors"`
}

// StatusCounts 是一个窗口内按状态分类的请求数。
type StatusCounts struct {
	Total           int64 `json:"total"`
	Status2xx       int64 `json:"status_2xx"`
	Status4xx       int64 `json:"status_4xx"`
	Status5xx       int64 `json:"status_5xx"`
	StatusCancelled int64 `json:"status_cancelled"`
	StatusOther     int64 `json:"status_other"`
}

/*
latencyBucketSteps 是允许的桶宽，从小到大。

所选跨度大约分成 40 个桶，桶宽向上取到下一档，所以「今天」在前 20 小时是半小时
一个桶，之后是一小时；「30 天」是一天一个桶。这样不管选多大的范围，图都看得清，
点数不会随流量增长。
*/
var latencyBucketSteps = []int64{
	30 * 60,
	60 * 60,
	2 * 60 * 60,
	3 * 60 * 60,
	6 * 60 * 60,
	12 * 60 * 60,
	24 * 60 * 60,
	2 * 24 * 60 * 60,
	7 * 24 * 60 * 60,
}

const latencyTargetBuckets = 40

func latencyBucketSeconds(spanSeconds int64) int64 {
	raw := spanSeconds / latencyTargetBuckets
	for _, step := range latencyBucketSteps {
		if raw <= step {
			return step
		}
	}
	// 超出表的范围（「全部」跨了好几年）：取整周。
	week := latencyBucketSteps[len(latencyBucketSteps)-1]
	return ((raw + week - 1) / week) * week
}

// overviewSpanSeconds 算出所选范围的跨度，用来定桶宽。跨度未知时返回 0（选了
// 「全部」而表是空的），调用方退回最小的桶宽。
func overviewSpanSeconds(ctx context.Context, database *sql.DB,
	window LogTopWindow, startAt, endAt string) (int64, error) {
	var start, end sql.NullInt64
	switch window {
	case LogTopWindowCustom:
		row := database.QueryRowContext(ctx,
			"SELECT CAST(strftime('%s', ?) AS INTEGER), CAST(strftime('%s', ?) AS INTEGER)",
			startAt, endAt)
		if err := row.Scan(&start, &end); err != nil {
			return 0, err
		}
	case LogTopWindowAll:
		// stats_hourly 比日志留得久，「全部」的起点以它为准。
		row := database.QueryRowContext(ctx,
			"SELECT MIN(hour_start), CAST(strftime('%s', 'now') AS INTEGER) FROM stats_hourly")
		if err := row.Scan(&start, &end); err != nil {
			return 0, err
		}
	default:
		// 截止表达式是本包的编译期常量，绝不来自调用方的输入。调用方算好了
		// 管理员的零点时，「今天」从那里开始。
		from, args := window.cutoffExpression(), []any(nil)
		if window == LogTopWindowToday && startAt != "" {
			from, args = "?", []any{startAt}
		}
		row := database.QueryRowContext(ctx,
			"SELECT CAST(strftime('%s', "+from+") AS INTEGER), CAST(strftime('%s', 'now') AS INTEGER)", args...)
		if err := row.Scan(&start, &end); err != nil {
			return 0, err
		}
	}
	if !start.Valid || !end.Valid || end.Int64 <= start.Int64 {
		return 0, nil
	}
	return end.Int64 - start.Int64, nil
}

// LogOverview 汇总所选窗口内的请求总数、状态分类、延迟统计，以及按时间分桶的
// 延迟序列。
//
// offsetSeconds 是管理员所在时区的 UTC 偏移。桶按它对齐，一天的桶从当地零点
// 开始，不是从 UTC 零点开始；UTC 零点在 UTC+8 是早上八点。
func LogOverview(ctx context.Context, database *sql.DB,
	window LogTopWindow, startAt, endAt string, offsetSeconds int64) (LogOverviewOut, error) {
	var out LogOverviewOut

	statsWindow, err := resolveStatsSpan(window, startAt, endAt, time.Now())
	if err != nil {
		return out, err
	}
	var predicate strings.Builder
	predicateArgs, err := appendLogTimePredicate(&predicate, nil, window, startAt, endAt)
	if err != nil {
		return out, err
	}
	predicate.WriteString(" AND " + countedRows)

	// 总计对窗口里的整小时读 stats_hourly，两端不足一小时的部分读日志。错误口径
	// 与前端一致（failedRows）。
	totals, err := queryStatsTotals(ctx, database, statsWindow)
	if err != nil {
		return out, err
	}
	out.TotalRequests = totals.requests
	out.ErrorRequests = totals.errors
	out.Status2xx, out.Status4xx, out.Status5xx = totals.status2xx, totals.status4xx, totals.status5xx
	out.StatusCancelled = totals.cancelled
	out.StatusOther = out.TotalRequests - out.Status2xx - out.Status4xx - out.Status5xx -
		out.StatusCancelled
	out.DurationCount = totals.durationCount
	if out.DurationCount > 0 {
		out.AvgDurationMs = float64(totals.durationSum) / float64(out.DurationCount)
		out.MinDurationMs = totals.durationMin.Int64
		out.MaxDurationMs = totals.durationMax.Int64
	}

	span, err := overviewSpanSeconds(ctx, database, window, startAt, endAt)
	if err != nil {
		return out, err
	}
	out.BucketSeconds = latencyBucketSteps[0]
	if span > 0 {
		out.BucketSeconds = latencyBucketSeconds(span)
	}

	// 一条分桶查询同时供出两个序列：COUNT(*) 数全部请求（请求量趋势），
	// AVG 只吃有效耗时（SQL 的 AVG 会忽略 CASE 落空的 NULL），错误数给
	// 状态卡的时间细带定位失败发生在哪些桶。
	seriesQuery := `
		SELECT
			((CAST(strftime('%s', created_at) AS INTEGER) + ?) / ?) * ? - ? AS bucket_epoch,
			COUNT(*),
			COALESCE(SUM(CASE WHEN ` + failedRows + ` THEN 1 ELSE 0 END), 0),
			AVG(CASE WHEN duration_ms IS NOT NULL AND duration_ms >= 0 THEN duration_ms END),
			COALESCE(SUM(CASE WHEN duration_ms IS NOT NULL AND duration_ms >= 0 THEN 1 ELSE 0 END), 0)
		FROM request_logs
		WHERE ` + predicate.String() + `
		GROUP BY bucket_epoch
		ORDER BY bucket_epoch ASC`
	seriesArgs := append([]any{offsetSeconds, out.BucketSeconds, out.BucketSeconds, offsetSeconds},
		predicateArgs...)
	// 桶是整小时、时区也是整小时，就和 stats_hourly 的小时对得齐，直接读它；
	// 30 分钟的桶或 +05:30 这样的时区改读日志。一个桶里若只有被重试取代的尝试，
	// 就没有请求可算，不显示。
	if offsetSeconds%3600 == 0 && out.BucketSeconds%3600 == 0 {
		source, sourceArgs := statsFacts(statsWindow)
		seriesQuery = `SELECT ((at + ?) / ?) * ? - ? AS bucket_epoch,
                SUM(requests), SUM(errors),
                SUM(duration_sum) * 1.0 / NULLIF(SUM(duration_count), 0), SUM(duration_count)
            FROM ` + source + `
            GROUP BY bucket_epoch HAVING SUM(requests) > 0 ORDER BY bucket_epoch`
		seriesArgs = append([]any{offsetSeconds, out.BucketSeconds, out.BucketSeconds, offsetSeconds},
			sourceArgs...)
	}
	rows, err := database.QueryContext(ctx, seriesQuery, seriesArgs...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	out.LatencySeries = []LatencyBucketOut{}
	out.RequestSeries = []RequestBucketOut{}
	for rows.Next() {
		var epoch, requests, bucketErrors, durationRows int64
		var avgMs sql.NullFloat64
		if err := rows.Scan(&epoch, &requests, &bucketErrors, &avgMs, &durationRows); err != nil {
			return out, err
		}
		out.RequestSeries = append(out.RequestSeries, RequestBucketOut{
			BucketEpoch: epoch,
			Count:       requests,
			Errors:      bucketErrors,
		})
		if durationRows > 0 && avgMs.Valid {
			out.LatencySeries = append(out.LatencySeries, LatencyBucketOut{
				BucketEpoch: epoch,
				AvgMs:       avgMs.Float64,
				Count:       durationRows,
			})
		}
	}
	if err := rows.Err(); err != nil {
		return out, err
	}

	previousCounts, hasPrevious, err := previousWindowCounts(ctx, database, window, startAt, endAt)
	if err != nil {
		return out, err
	}
	if hasPrevious {
		out.PreviousTotal = &previousCounts.Total
		out.PreviousStatus = &previousCounts
	}

	if err := fillLatencyQuantiles(ctx, database, &out, predicate.String(), predicateArgs,
		offsetSeconds); err != nil {
		return out, err
	}
	return out, nil
}

// maxQuantileDurations 限制算分位数时最多缓冲多少行。超过它，分位数就留作 null，
// 免得控制台每次加载都做一遍没有上限的扫描和排序；有保留期在，窗口通常远小于
// 这个数。
const maxQuantileDurations = 200_000

// fillLatencyQuantiles 把窗口内的耗时按桶排好序扫一遍，填上每个桶和整个窗口的
// 最近秩 P50/P95/P99。SQLite 没有百分位聚合函数，行数又有保留期限制，所以在 Go
// 里靠一次有序扫描算出来最省。
func fillLatencyQuantiles(ctx context.Context, database *sql.DB, out *LogOverviewOut,
	predicate string, predicateArgs []any, offsetSeconds int64) error {
	if out.DurationCount == 0 || out.DurationCount > maxQuantileDurations {
		return nil
	}

	// ORDER BY 先按桶、再按耗时，扫出来每个桶的切片就是有序的，不用逐桶再排；
	// 整个窗口的切片只排一次。
	durationsQuery := `
		SELECT ((CAST(strftime('%s', created_at) AS INTEGER) + ?) / ?) * ? - ? AS bucket_epoch, duration_ms
		FROM request_logs
		WHERE ` + predicate + ` AND duration_ms IS NOT NULL AND duration_ms >= 0
		ORDER BY bucket_epoch ASC, duration_ms ASC`
	args := append([]any{offsetSeconds, out.BucketSeconds, out.BucketSeconds, offsetSeconds},
		predicateArgs...)
	rows, err := database.QueryContext(ctx, durationsQuery, args...)
	if err != nil {
		return err
	}
	defer rows.Close()

	byBucket := make(map[int64][]float64, len(out.LatencySeries))
	all := make([]float64, 0, out.DurationCount)
	for rows.Next() {
		var epoch int64
		var durationMs float64
		if err := rows.Scan(&epoch, &durationMs); err != nil {
			return err
		}
		byBucket[epoch] = append(byBucket[epoch], durationMs)
		all = append(all, durationMs)
	}
	if err := rows.Err(); err != nil {
		return err
	}

	// 前面的计数大多来自 stats_hourly，对应的日志可能已按保留期清掉；窗口也在
	// 往前滑，边缘的行可能刚好移出。一行都不剩的话，下面会对空切片取下标。
	if len(all) == 0 {
		return nil
	}

	for i := range out.LatencySeries {
		bucket := &out.LatencySeries[i]
		durations := byBucket[bucket.BucketEpoch]
		if len(durations) == 0 {
			continue
		}
		p50, p95, p99 := quantiles(durations)
		bucket.P50Ms, bucket.P95Ms, bucket.P99Ms = &p50, &p95, &p99
	}
	slices.Sort(all)
	p50, p95, p99 := quantiles(all)
	out.P50DurationMs, out.P95DurationMs, out.P99DurationMs = &p50, &p95, &p99
	return nil
}

// quantiles 返回升序切片的最近秩 P50/P95/P99。
func quantiles(sorted []float64) (float64, float64, float64) {
	rank := func(p float64) int {
		index := int(math.Ceil(p * float64(len(sorted))))
		return min(max(index, 1), len(sorted))
	}
	return sorted[rank(0.50)-1], sorted[rank(0.95)-1], sorted[rank(0.99)-1]
}

/*
previousWindowCounts 统计"上一个同长周期"的请求总数与分类计数。今天对比

	昨天同时段（截至当前时刻），避免半天的今天永远输给完整的昨天；固定窗口
	整体后移一个窗口长度；自定义区间取等长的前置区间；"全部"没有可比周期。
*/
func previousWindowCounts(ctx context.Context, database *sql.DB,
	window LogTopWindow, startAt, endAt string) (StatusCounts, bool, error) {
	var counts StatusCounts
	now := time.Now().Unix()
	day := int64(24 * 3600)

	var previous statsSpan
	switch window {
	case LogTopWindowCustom:
		current, err := resolveStatsSpan(window, startAt, endAt, time.Now())
		if err != nil {
			return counts, false, err
		}
		previous = statsSpan{start: 2*current.start - current.end, end: current.start}
	case LogTopWindowToday:
		// 昨天零点到昨天此刻；调用方算好了管理员的零点时，以那个零点为准。
		current, err := resolveStatsSpan(window, startAt, endAt, time.Now())
		if err != nil {
			return counts, false, err
		}
		previous = statsSpan{start: current.start - day, end: now - day}
	case LogTopWindowOneDay:
		previous = statsSpan{start: now - 2*day, end: now - day}
	case LogTopWindowThreeDays:
		previous = statsSpan{start: now - 6*day, end: now - 3*day}
	case LogTopWindowSevenDays:
		previous = statsSpan{start: now - 14*day, end: now - 7*day}
	case LogTopWindowThirtyDays:
		previous = statsSpan{start: now - 60*day, end: now - 30*day}
	default:
		// 「全部」之前没有更早的周期。
		return counts, false, nil
	}

	totals, err := queryStatsTotals(ctx, database, previous)
	if err != nil {
		return counts, false, err
	}
	counts = StatusCounts{
		Total:           totals.requests,
		Status2xx:       totals.status2xx,
		Status4xx:       totals.status4xx,
		Status5xx:       totals.status5xx,
		StatusCancelled: totals.cancelled,
	}
	counts.StatusOther = counts.Total - counts.Status2xx - counts.Status4xx - counts.Status5xx -
		counts.StatusCancelled
	return counts, true, nil
}
