package db

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/liguangsheng/wildtoken/internal/apperr"
)

// stats_hourly 按 UTC 小时、渠道和模型存放看板要统计的数。时间范围长时，每小时
// 只从它读几行，不用读每个请求：以前逐个读，180 天的日志算 30 天概览要 1.5 秒，
// 算全部时间的排行要 18 秒，超过了查询超时。与 usage_hourly 一样，保留期清理
// 不会让它变少。
//
// 范围里完整的小时从这里取，首尾不满一小时的部分从 request_logs 取。两边都通过
// statsColumns 读行，口径一致。

// statsColumn 是 stats_hourly 的一个计数列，以及一个日志行往里加多少。
type statsColumn struct {
	name string
	// fact 是一行的贡献：按条件计数的是 1 或 0，其余是具体数值。
	fact string
	// fold 是合并各行贡献的聚合函数：SUM、MIN 或 MAX。
	fold string
}

// countIf 在条件成立时为 1，否则为 0；操作数为 NULL 时算 0。
func countIf(condition string) string {
	return "CASE WHEN " + condition + " THEN 1 ELSE 0 END"
}

// statsColumns 里的请求数不含被重试取代的尝试；尝试数则每行都算，记在请求到过的
// 渠道上。
var statsColumns = []statsColumn{
	{"requests", countIf("retried = 0"), "SUM"},
	{"errors", countIf("retried = 0 AND " + failedRows), "SUM"},
	{"cancelled", countIf("retried = 0 AND " + cancelledRows), "SUM"},
	{"status_2xx", countIf("retried = 0 AND status_code >= 200 AND status_code < 300"), "SUM"},
	{"status_4xx", countIf("retried = 0 AND status_code >= 400 AND status_code < 500 AND status_code <> 499"), "SUM"},
	{"status_5xx", countIf("retried = 0 AND status_code >= 500"), "SUM"},
	{"duration_count", countIf("retried = 0 AND duration_ms >= 0"), "SUM"},
	{"duration_sum", "CASE WHEN retried = 0 AND duration_ms >= 0 THEN duration_ms ELSE 0 END", "SUM"},
	{"duration_min", "CASE WHEN retried = 0 AND duration_ms >= 0 THEN duration_ms END", "MIN"},
	{"duration_max", "CASE WHEN retried = 0 AND duration_ms >= 0 THEN duration_ms END", "MAX"},
	{"token_requests", countIf("retried = 0 AND total_tokens IS NOT NULL"), "SUM"},
	{"attempts", "1", "SUM"},
	{"attempt_errors", countIf(failedRows), "SUM"},
	{"attempt_duration_count", countIf("duration_ms >= 0"), "SUM"},
	{"attempt_duration_sum", "CASE WHEN duration_ms >= 0 THEN duration_ms ELSE 0 END", "SUM"},
	{"total_tokens", "COALESCE(total_tokens, 0)", "SUM"},
	{"prompt_tokens", "COALESCE(prompt_tokens, 0)", "SUM"},
	{"prompt_cached_tokens", "COALESCE(prompt_cached_tokens, 0)", "SUM"},
}

// 日志行归类用的键。没有渠道的行 upstream_id 为 0，没有模型的行 model 为空串。
const (
	statsHourExpr    = "CAST(strftime('%s', created_at) AS INTEGER) / 3600 * 3600"
	statsChannelExpr = "COALESCE(upstream_id, 0)"
	statsModelExpr   = "COALESCE(" + actualModelExpression + ", '')"
	statsNameExpr    = "COALESCE(TRIM(upstream_name), '')"
)

const createStatsHourly = `
CREATE TABLE stats_hourly (
    hour_start             INTEGER NOT NULL,
    upstream_id            INTEGER NOT NULL,
    model                  TEXT NOT NULL,
    upstream_name          TEXT NOT NULL DEFAULT '',
    requests               INTEGER NOT NULL DEFAULT 0,
    errors                 INTEGER NOT NULL DEFAULT 0,
    cancelled              INTEGER NOT NULL DEFAULT 0,
    status_2xx             INTEGER NOT NULL DEFAULT 0,
    status_4xx             INTEGER NOT NULL DEFAULT 0,
    status_5xx             INTEGER NOT NULL DEFAULT 0,
    duration_count         INTEGER NOT NULL DEFAULT 0,
    duration_sum           INTEGER NOT NULL DEFAULT 0,
    duration_min           INTEGER,
    duration_max           INTEGER,
    token_requests         INTEGER NOT NULL DEFAULT 0,
    attempts               INTEGER NOT NULL DEFAULT 0,
    attempt_errors         INTEGER NOT NULL DEFAULT 0,
    attempt_duration_count INTEGER NOT NULL DEFAULT 0,
    attempt_duration_sum   INTEGER NOT NULL DEFAULT 0,
    total_tokens           INTEGER NOT NULL DEFAULT 0,
    prompt_tokens          INTEGER NOT NULL DEFAULT 0,
    prompt_cached_tokens   INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (hour_start, upstream_id, model)
) WITHOUT ROWID;`

// statsColumnList 返回 "hour_start, upstream_id, model, upstream_name,
// requests, …"。
func statsColumnList() string {
	names := []string{"hour_start", "upstream_id", "model", "upstream_name"}
	for _, column := range statsColumns {
		names = append(names, column.name)
	}
	return strings.Join(names, ", ")
}

// statsRollup 是一条 SELECT，把符合 where 的 request_logs 行汇总成 stats_hourly
// 的行，列的顺序同 statsColumnList。
func statsRollup(where string) string {
	var query strings.Builder
	fmt.Fprintf(&query, "SELECT %s, %s, %s, MAX(%s)", statsHourExpr, statsChannelExpr,
		statsModelExpr, statsNameExpr)
	for _, column := range statsColumns {
		fmt.Fprintf(&query, ", %s(%s)", column.fold, column.fact)
	}
	fmt.Fprintf(&query, " FROM request_logs WHERE (%s) AND strftime('%%s', created_at) IS NOT NULL"+
		" GROUP BY 1, 2, 3", where)
	return query.String()
}

// statsUpsert 把一行 stats_hourly 并入已有的那行。名称取最新给出的，耗时的上
// 下界取两者中更宽的。
func statsUpsert() string {
	var query strings.Builder
	query.WriteString(` ON CONFLICT (hour_start, upstream_id, model) DO UPDATE SET
        upstream_name = CASE WHEN excluded.upstream_name <> '' THEN excluded.upstream_name
                             ELSE upstream_name END`)
	for _, column := range statsColumns {
		switch column.fold {
		case "SUM":
			fmt.Fprintf(&query, ", %[1]s = %[1]s + excluded.%[1]s", column.name)
		default:
			fmt.Fprintf(&query, ", %[1]s = %[2]s(COALESCE(%[1]s, excluded.%[1]s), COALESCE(excluded.%[1]s, %[1]s))",
				column.name, column.fold)
		}
	}
	return query.String()
}

// AddStats 把 id 在 [firstID, lastID] 内的 request_logs 行累加进 stats_hourly。要
// 在插入这些行的事务里执行：事务内一批的 id 是连续的，总数也只在这些行提交时才变。
func AddStats(ctx context.Context, q Queryer, firstID, lastID int64) error {
	_, err := q.ExecContext(ctx, "INSERT INTO stats_hourly ("+statsColumnList()+") "+
		statsRollup("id BETWEEN ? AND ?")+statsUpsert(), firstID, lastID)
	if err != nil {
		return apperr.Database(err)
	}
	return nil
}

// ensureStatsHourly 建 stats_hourly 表，并把磁盘上的日志汇总进去，在一个事务里
// 完成。表已存在就什么都不做，再填一次会把每行重复计入。升级前已清理的日志不补算。
func ensureStatsHourly(ctx context.Context, database *sql.DB) error {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var exists int64
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'stats_hourly'").
		Scan(&exists); err != nil {
		return err
	}
	if exists != 0 {
		return nil
	}

	for _, statement := range []string{
		createStatsHourly,
		"INSERT INTO stats_hourly (" + statsColumnList() + ") " + statsRollup("1 = 1"),
	} {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("create stats_hourly: %w", err)
		}
	}
	return tx.Commit()
}

// statsSpan 是以 unix 秒表示的时间窗 [start, end)。start 为 0 表示没有下界，end
// 为 0 表示没有上界。
type statsSpan struct {
	start, end int64
}

const statsTimeLayout = "2006-01-02 15:04:05"

func parseUTCSeconds(value string) (int64, error) {
	parsed, err := time.Parse(statsTimeLayout, value)
	if err != nil {
		return 0, apperr.BadRequest("invalid timestamp " + value)
	}
	return parsed.Unix(), nil
}

// resolveStatsSpan 把 appendLogTimePredicate 的时间窗换算成 statsSpan。滚动窗口
// 从现在往回算：7 天就是 7 × 24 小时，与 SQLite 的 '-7 days' 一致。
func resolveStatsSpan(window LogTopWindow, startAt, endAt string, now time.Time) (statsSpan, error) {
	day := int64(24 * 3600)
	switch window {
	case LogTopWindowAll:
		return statsSpan{}, nil
	case LogTopWindowCustom:
		if startAt == "" || endAt == "" {
			return statsSpan{}, apperr.BadRequest("custom window requires start_date and end_date")
		}
		start, err := parseUTCSeconds(startAt)
		if err != nil {
			return statsSpan{}, err
		}
		end, err := parseUTCSeconds(endAt)
		if err != nil {
			return statsSpan{}, err
		}
		return statsSpan{start: start, end: end}, nil
	case LogTopWindowToday:
		if startAt != "" {
			start, err := parseUTCSeconds(startAt)
			return statsSpan{start: start}, err
		}
		return statsSpan{start: localDayStartUnixSeconds(now)}, nil
	case LogTopWindowOneDay:
		return statsSpan{start: now.Unix() - day}, nil
	case LogTopWindowThreeDays:
		return statsSpan{start: now.Unix() - 3*day}, nil
	case LogTopWindowSevenDays:
		return statsSpan{start: now.Unix() - 7*day}, nil
	case LogTopWindowThirtyDays:
		return statsSpan{start: now.Unix() - 30*day}, nil
	}
	return statsSpan{}, apperr.BadRequest("invalid log statistics window")
}

// statsFacts 给出覆盖 span 的 FROM 来源，列与 stats_hourly 相同，另加一列 at：
// 完整的小时取自 stats_hourly，首尾不满一小时的部分取自 request_logs 的行。at
// 在前者是该小时的起点，在后者是该行所在的秒。
//
// 例如查 09:20–14:05：10:00–14:00 读 stats_hourly，09:20–10:00 和 14:00–14:05
// 读日志。
func statsFacts(span statsSpan) (string, []any) {
	from := span.start
	if from%3600 != 0 {
		from = (from/3600 + 1) * 3600
	}
	to := span.end
	if to != 0 {
		to = to / 3600 * 3600
	}

	var parts []string
	var args []any
	raw := func(start, end int64) {
		parts = append(parts, statsRawFacts()+" WHERE created_at >= ? AND created_at < ?")
		args = append(args, time.Unix(start, 0).UTC().Format(statsTimeLayout),
			time.Unix(end, 0).UTC().Format(statsTimeLayout))
	}

	if to != 0 && from >= to {
		// 中间没有完整的小时，全部从日志读。
		raw(span.start, span.end)
	} else {
		hours := "SELECT hour_start AS at, " + strings.TrimPrefix(statsColumnList(), "hour_start, ") +
			" FROM stats_hourly WHERE hour_start >= ?"
		args = append(args, from)
		if to != 0 {
			hours += " AND hour_start < ?"
			args = append(args, to)
		}
		parts = append(parts, hours)
		if span.start != 0 && span.start < from {
			raw(span.start, from)
		}
		if to != 0 && to < span.end {
			raw(to, span.end)
		}
	}
	return "(" + strings.Join(parts, " UNION ALL ") + ")", args
}

// statsRawFacts 按 stats_hourly 的列查出 request_logs 的行，每个日志行一条。
func statsRawFacts() string {
	var query strings.Builder
	fmt.Fprintf(&query, "SELECT CAST(strftime('%%s', created_at) AS INTEGER) AS at, %s AS upstream_id, "+
		"%s AS model, %s AS upstream_name", statsChannelExpr, statsModelExpr, statsNameExpr)
	for _, column := range statsColumns {
		fmt.Fprintf(&query, ", %s AS %s", column.fact, column.name)
	}
	query.WriteString(" FROM request_logs")
	return query.String()
}

// statsTotals 是请求的各项计数在一个时间窗内的合计，不含按尝试统计的几列。
type statsTotals struct {
	requests, errors, cancelled             int64
	status2xx, status4xx, status5xx         int64
	durationCount, durationSum              int64
	durationMin, durationMax                sql.NullInt64
	tokenRequests                           int64
	totalTokens, promptTokens, promptCached int64
}

func queryStatsTotals(ctx context.Context, q Queryer, span statsSpan) (statsTotals, error) {
	source, args := statsFacts(span)
	var totals statsTotals
	err := q.QueryRowContext(ctx, `SELECT
            COALESCE(SUM(requests), 0), COALESCE(SUM(errors), 0), COALESCE(SUM(cancelled), 0),
            COALESCE(SUM(status_2xx), 0), COALESCE(SUM(status_4xx), 0), COALESCE(SUM(status_5xx), 0),
            COALESCE(SUM(duration_count), 0), COALESCE(SUM(duration_sum), 0),
            MIN(duration_min), MAX(duration_max),
            COALESCE(SUM(token_requests), 0),
            COALESCE(SUM(total_tokens), 0), COALESCE(SUM(prompt_tokens), 0),
            COALESCE(SUM(prompt_cached_tokens), 0)
        FROM `+source, args...).Scan(&totals.requests, &totals.errors, &totals.cancelled,
		&totals.status2xx, &totals.status4xx, &totals.status5xx,
		&totals.durationCount, &totals.durationSum, &totals.durationMin, &totals.durationMax,
		&totals.tokenRequests, &totals.totalTokens, &totals.promptTokens, &totals.promptCached)
	if err != nil {
		return totals, apperr.Database(err)
	}
	return totals, nil
}

// ChannelTotalsOut 是一个渠道自有 stats_hourly 以来的流量。
type ChannelTotalsOut struct {
	UpstreamID         int64
	Attempts           int64
	PromptCachedTokens int64
	PromptTokens       int64
	TotalTokens        int64
}

// ChannelTotals 汇总每个渠道的流量：它承接的每次尝试、花掉的每个 token。数据读
// 自 stats_hourly，保留期清理不会让它变少；从日志读要扫全部行，180 天的流量要
// 4.2 秒。
func ChannelTotals(ctx context.Context, database *sql.DB) ([]ChannelTotalsOut, error) {
	rows, err := database.QueryContext(ctx, `SELECT upstream_id, SUM(attempts),
            SUM(prompt_cached_tokens), SUM(prompt_tokens), SUM(total_tokens)
        FROM stats_hourly WHERE upstream_id <> 0 GROUP BY upstream_id`)
	if err != nil {
		return nil, apperr.Database(err)
	}
	defer rows.Close()

	var totals []ChannelTotalsOut
	for rows.Next() {
		var row ChannelTotalsOut
		if err := rows.Scan(&row.UpstreamID, &row.Attempts, &row.PromptCachedTokens,
			&row.PromptTokens, &row.TotalTokens); err != nil {
			return nil, apperr.Database(err)
		}
		totals = append(totals, row)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Database(err)
	}
	return totals, nil
}
