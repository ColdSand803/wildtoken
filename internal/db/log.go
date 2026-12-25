package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/liguangsheng/wildtoken/internal/apperr"
	"github.com/liguangsheng/wildtoken/internal/logbody"
	"github.com/liguangsheng/wildtoken/internal/models"
)

const (
	// logBodyCleanupBatchSize 是一批清理多少行。
	//
	// 清理只是按范围删除正文记录，再改一个标志，不解析 JSON。批要够大，才跑得过
	// 不停写入的网关：旧版本每 25ms 清 8 行，一秒约 320 行，网关再忙一点，存
	// 下的正文就一直涨，保留条数策略永远追不上。
	logBodyCleanupBatchSize  int64 = 1000
	logBodyCleanupBatchPause       = 25 * time.Millisecond
	// logDeleteBatchSize 是一次删除多少行过期日志。
	//
	// 比正文那边的批大，因为这里每行只是删除，不用重写 JSON，而且保留期清理要
	// 处理整整一个窗口。
	logDeleteBatchSize  int64 = 500
	logDeleteBatchPause       = 25 * time.Millisecond
	// actualModelExpression 优先取实际发给上游的模型。`model` 留作兼容兜底，给
	// 加入 `upstream_model` 之前写下的日志用。
	actualModelExpression = "COALESCE(NULLIF(TRIM(upstream_model), ''), NULLIF(TRIM(model), ''))"
)

// failedRows 是失败的请求：没有状态码，或状态码不是 2xx。499 是客户端自己挂断，
// 不算失败。
const failedRows = "(status_code IS NULL OR ((status_code < 200 OR status_code >= 300) AND status_code <> 499))"

// cancelledRows 是客户端挂断的请求。
const cancelledRows = "status_code = 499"

// failedStatus 按 failedRows 的标准判断单个状态码。
func failedStatus(status *int32) bool {
	return status == nil || ((*status < 200 || *status >= 300) && *status != 499)
}

// countedRows 只留下代表请求的行。retried 的行是请求中途失败的一次尝试，请求的
// 结果记在另一行：把它也计入，重试过一次的请求就像是两个，其中一个还失败了。
const countedRows = "retried = 0"

// logListColumns 是 RequestLogOut 对应的查询列。
const logListColumns = `id, created_at, method, path,
                downstream_token_id, downstream_token_name,
                client_ip, client_type, declared_client,
                upstream_id, upstream_name, upstream_key_id, upstream_key_name,
                model, request_model, upstream_model,
                reasoning_effort, upstream_reasoning_effort, response_reasoning_effort,
                stream, status_code,
                prompt_tokens, completion_tokens, total_tokens,
                prompt_cached_tokens, cache_creation_tokens, completion_reasoning_tokens,
                duration_ms, first_token_ms,
                error, request_id, retried`

// LogTopWindow 是排行接口接受的统计窗口。
type LogTopWindow int

const (
	LogTopWindowToday LogTopWindow = iota
	LogTopWindowOneDay
	LogTopWindowThreeDays
	LogTopWindowSevenDays
	LogTopWindowThirtyDays
	LogTopWindowAll
	LogTopWindowCustom
)

// ParseLogTopWindow 把查询参数的值对应到窗口。
func ParseLogTopWindow(value string) (LogTopWindow, bool) {
	switch value {
	case "today":
		return LogTopWindowToday, true
	case "1d":
		return LogTopWindowOneDay, true
	case "3d":
		return LogTopWindowThreeDays, true
	case "7d":
		return LogTopWindowSevenDays, true
	case "30d":
		return LogTopWindowThirtyDays, true
	case "all":
		return LogTopWindowAll, true
	case "default":
		return LogTopWindowThirtyDays, true
	case "custom":
		return LogTopWindowCustom, true
	default:
		return 0, false
	}
}

func (w LogTopWindow) QueryValue() string {
	switch w {
	case LogTopWindowToday:
		return "today"
	case LogTopWindowOneDay:
		return "1d"
	case LogTopWindowThreeDays:
		return "3d"
	case LogTopWindowSevenDays:
		return "7d"
	case LogTopWindowThirtyDays:
		return "30d"
	case LogTopWindowAll:
		return "all"
	case LogTopWindowCustom:
		return "custom"
	default:
		return ""
	}
}

func (w LogTopWindow) cutoffExpression() string {
	switch w {
	case LogTopWindowToday:
		return "datetime('now', 'localtime', 'start of day', 'utc')"
	case LogTopWindowOneDay:
		return "datetime('now', '-1 day')"
	case LogTopWindowThreeDays:
		return "datetime('now', '-3 days')"
	case LogTopWindowSevenDays:
		return "datetime('now', '-7 days')"
	case LogTopWindowThirtyDays:
		return "datetime('now', '-30 days')"
	default:
		return ""
	}
}

func appendLogTimePredicate(query *strings.Builder, args []any, window LogTopWindow,
	startAt, endAt string) ([]any, error) {
	switch window {
	case LogTopWindowAll:
		query.WriteString("1 = 1")
	case LogTopWindowCustom:
		if startAt == "" || endAt == "" {
			return nil, apperr.BadRequest("custom window requires start_date and end_date")
		}
		query.WriteString("created_at >= ? AND created_at < ?")
		args = append(args, startAt, endAt)
	case LogTopWindowToday:
		// 知道管理员时区的调用方会传入当地今天的起点；没传时，「今天」按
		// 服务器的时区算。
		if startAt == "" {
			fmt.Fprintf(query, "created_at >= %s", window.cutoffExpression())
		} else {
			query.WriteString("created_at >= ?")
			args = append(args, startAt)
		}
	default:
		cutoff := window.cutoffExpression()
		if cutoff == "" {
			return nil, apperr.BadRequest("invalid log statistics window")
		}
		fmt.Fprintf(query, "created_at >= %s", cutoff)
	}
	return args, nil
}

// detachLogBatch 限定 detachLogs 一轮最多处理多少行。
const detachLogBatch = 5000

// detachLogs 在删除某一行之前，先用一串短事务清掉 request_logs 里指向它的引用。
//
// ON DELETE SET NULL 也会做这件事，但它在 DELETE 里用一条语句做完，全程占着
// 写锁：桌面机上每 30 万条日志要 0.9 秒。超过 5 秒的 busy_timeout，期间的编辑会
// 以 "database is locked" 失败；超过日志写入器的 15 秒期限，就丢掉一批日志。先
// 清过一遍，随后的 DELETE 只剩这期间新到的要清。
//
// column 是本包自己的列名，绝不来自调用方的输入。
func detachLogs(ctx context.Context, database *sql.DB, column string, id int64) error {
	query := fmt.Sprintf(`UPDATE request_logs SET %[1]s = NULL
        WHERE id IN (SELECT id FROM request_logs WHERE %[1]s = ? LIMIT ?)`, column)
	for {
		result, err := database.ExecContext(ctx, query, id, detachLogBatch)
		if err != nil {
			return apperr.Database(err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return apperr.Database(err)
		}
		if affected < detachLogBatch {
			return nil
		}
	}
}

// LogFilter 缩小日志列表的范围，字段为 nil 表示不用这项筛选。
type LogFilter struct {
	UpstreamID   *int64
	UpstreamName *string
	TokenName    *string
	Model        *string
	ClientIP     *string
	Search       *string
	Status       *string
	ClientType   *string
}

// appendFilters 追加 WHERE 片段和对应的绑定值。
func (f LogFilter) appendFilters(query *strings.Builder, args []any) []any {
	if f.UpstreamID != nil {
		query.WriteString(" AND upstream_id = ?")
		args = append(args, *f.UpstreamID)
	}
	// 每个框是一组条件。组内任一列命中即可，组间取交集。
	contains := func(term *string, columns ...string) {
		if term == nil {
			return
		}
		query.WriteString(" AND (")
		for i, column := range columns {
			if i > 0 {
				query.WriteString(" OR ")
			}
			// instr 按字面匹配，包括 %、_ 和反斜杠。
			fmt.Fprintf(query, "instr(lower(%s), lower(?)) > 0", column)
			args = append(args, *term)
		}
		query.WriteByte(')')
	}
	contains(f.UpstreamName, "upstream_name")
	contains(f.TokenName, "downstream_token_name")
	contains(f.ClientIP, "client_ip")
	contains(f.Model, "model", "request_model", "upstream_model")
	contains(f.Search, "model", "request_model", "upstream_model", "upstream_name",
		"downstream_token_name", "client_ip", "error", "id", "status_code")

	if f.Status != nil {
		switch *f.Status {
		case "2xx":
			query.WriteString(" AND status_code BETWEEN 200 AND 299")
		case "4xx":
			query.WriteString(" AND status_code BETWEEN 400 AND 499")
		case "5xx":
			query.WriteString(" AND status_code BETWEEN 500 AND 599")
		case "none":
			query.WriteString(" AND status_code IS NULL")
		}
	}
	if f.ClientType != nil {
		query.WriteString(" AND client_type = ?")
		args = append(args, *f.ClientType)
	}
	return args
}

// logClientTypesQuery 每种客户端类型只读一条索引项：每一步直接定位到上一个类型
// 之后的第一个类型，不用读每一行。
const logClientTypesQuery = `WITH RECURSIVE seen(client_type) AS (
        SELECT MIN(client_type) FROM request_logs
        UNION ALL
        SELECT (SELECT MIN(client_type) FROM request_logs WHERE client_type > seen.client_type)
        FROM seen WHERE seen.client_type IS NOT NULL)
    SELECT client_type FROM seen WHERE client_type IS NOT NULL`

// LogClientTypes 按名称顺序列出日志里有过的客户端类型，也就是日志页客户端筛选的
// 选项，如 ["axonhub", "claude", "pi"]。
func LogClientTypes(ctx context.Context, database *sql.DB) ([]string, error) {
	rows, err := database.QueryContext(ctx, logClientTypesQuery)
	if err != nil {
		return nil, apperr.Database(err)
	}
	defer rows.Close()

	types := []string{}
	for rows.Next() {
		var clientType string
		if err := rows.Scan(&clientType); err != nil {
			return nil, apperr.Database(err)
		}
		types = append(types, clientType)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Database(err)
	}
	return types, nil
}

// LogCursor 是键集（keyset）分页的位置，下一页从这里接着取。
type LogCursor struct {
	CreatedAt string
	ID        int64
}

func scanLogListRow(row interface{ Scan(...any) error }) (models.RequestLogOut, error) {
	var entry models.RequestLogOut
	var downstreamTokenID, upstreamID sql.NullInt64
	var downstreamTokenName, upstreamName, model, requestModel, upstreamModel sql.NullString
	var reasoningEffort, upstreamReasoningEffort, responseReasoningEffort, logError sql.NullString
	var statusCode, promptTokens, completionTokens, totalTokens sql.NullInt64
	var promptCachedTokens, cacheCreationTokens, completionReasoningTokens sql.NullInt64
	var durationMs, firstTokenMs, requestID sql.NullInt64
	var clientIP, declaredClient sql.NullString

	err := row.Scan(&entry.ID, &entry.CreatedAt, &entry.Method, &entry.Path,
		&downstreamTokenID, &downstreamTokenName, &clientIP, &entry.ClientType, &declaredClient,
		&upstreamID, &upstreamName, &entry.UpstreamKeyID, &entry.UpstreamKeyName,
		&model, &requestModel, &upstreamModel,
		&reasoningEffort, &upstreamReasoningEffort, &responseReasoningEffort,
		&entry.Stream, &statusCode,
		&promptTokens, &completionTokens, &totalTokens,
		&promptCachedTokens, &cacheCreationTokens, &completionReasoningTokens,
		&durationMs, &firstTokenMs, &logError, &requestID, &entry.Retried)
	if err != nil {
		return entry, err
	}

	entry.RequestID = nullInt64Ptr(requestID)
	entry.DownstreamTokenID = nullInt64Ptr(downstreamTokenID)
	entry.UpstreamID = nullInt64Ptr(upstreamID)
	entry.DownstreamTokenName = nullStringPtr(downstreamTokenName)
	entry.ClientIP = nullStringPtr(clientIP)
	entry.DeclaredClient = nullStringPtr(declaredClient)
	entry.UpstreamName = nullStringPtr(upstreamName)
	entry.Model = nullStringPtr(model)
	entry.RequestModel = nullStringPtr(requestModel)
	entry.UpstreamModel = nullStringPtr(upstreamModel)
	entry.ReasoningEffort = nullStringPtr(reasoningEffort)
	entry.UpstreamReasoningEffort = nullStringPtr(upstreamReasoningEffort)
	entry.ResponseReasoningEffort = nullStringPtr(responseReasoningEffort)
	entry.Error = nullStringPtr(logError)
	entry.StatusCode = nullInt32Ptr(statusCode)
	entry.PromptTokens = nullInt32Ptr(promptTokens)
	entry.CompletionTokens = nullInt32Ptr(completionTokens)
	entry.TotalTokens = nullInt32Ptr(totalTokens)
	entry.PromptCachedTokens = nullInt32Ptr(promptCachedTokens)
	entry.CacheCreationTokens = nullInt32Ptr(cacheCreationTokens)
	entry.CompletionReasoningTokens = nullInt32Ptr(completionReasoningTokens)
	entry.DurationMs = nullInt32Ptr(durationMs)
	entry.FirstTokenMs = nullInt32Ptr(firstTokenMs)
	return entry, nil
}

// LogQueryTimeout 限制一次日志列表查询最长能跑多久。
//
// 状态筛选和搜索用不了索引：status_code 没有索引，搜索则在字段的任意位置匹配
// 子串。LIMIT 限的是返回的行数，不是检查的行数，所以命中极少或没有命中的筛选会
// 读完整张表。连接池里本来就没几个连接，它占住一个，代理路径就得等。有了期限，
// 管理员看到的是报错，而不是网关跟着停顿。
const LogQueryTimeout = 10 * time.Second

// ListLogs 返回一页日志，最新的在前。游标优先于 offset，新日志不断写入时，页的
// 边界也不会变。
func ListLogs(ctx context.Context, database *sql.DB, limit, offset int32,
	cursor *LogCursor, filter LogFilter) ([]models.RequestLogOut, error) {
	ctx, cancel := context.WithTimeout(ctx, LogQueryTimeout)
	defer cancel()

	var query strings.Builder
	query.WriteString("SELECT " + logListColumns + " FROM request_logs WHERE 1 = 1")

	args := filter.appendFilters(&query, nil)
	if cursor != nil {
		query.WriteString(" AND (created_at < ? OR (created_at = ? AND id < ?))")
		args = append(args, cursor.CreatedAt, cursor.CreatedAt, cursor.ID)
	}
	query.WriteString(" ORDER BY created_at DESC, id DESC LIMIT ?")
	args = append(args, limit)
	if cursor == nil {
		query.WriteString(" OFFSET ?")
		args = append(args, offset)
	}

	rows, err := database.QueryContext(ctx, query.String(), args...)
	if err != nil {
		return nil, apperr.Database(err)
	}
	defer rows.Close()

	entries := []models.RequestLogOut{}
	for rows.Next() {
		entry, err := scanLogListRow(rows)
		if err != nil {
			return nil, apperr.Database(err)
		}
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Database(err)
	}
	return entries, nil
}

// GetLogDetail 返回一条日志和采集到的载荷，找不到时 ok=false。所属请求有多次
// 尝试时，把它们全部列出。
func GetLogDetail(ctx context.Context, database *sql.DB, logID int64) (models.RequestLogDetailOut, bool, error) {
	var detail models.RequestLogDetailOut
	row := database.QueryRowContext(ctx,
		"SELECT "+logListColumns+" FROM request_logs WHERE id = ?", logID)
	entry, err := scanLogListRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return detail, false, nil
	}
	if err != nil {
		return detail, false, apperr.Database(err)
	}
	detail.RequestLogOut = entry

	if entry.RequestID != nil {
		attempts, err := requestAttempts(ctx, database, *entry.RequestID)
		if err != nil {
			return detail, false, err
		}
		// 只有一行时它就是整个请求，没有尝试链可展示。
		if len(attempts) > 1 {
			detail.Attempts = attempts
		}
	}

	snapshots, found, err := loadLogSnapshots(ctx, database, logID,
		logbody.SlotDownstreamRequest, logbody.SlotUpstreamRequest,
		logbody.SlotUpstreamResponse, logbody.SlotDownstreamResponse)
	if err != nil || !found {
		// 走到这里才找不到，说明日志在两次读取之间删掉了。
		return detail, false, err
	}
	detail.DownstreamRequest = snapshots[logbody.SlotDownstreamRequest]
	detail.UpstreamRequest = snapshots[logbody.SlotUpstreamRequest]
	detail.UpstreamResponse = snapshots[logbody.SlotUpstreamResponse]
	detail.DownstreamResponse = snapshots[logbody.SlotDownstreamResponse]
	return detail, true, nil
}

// LogSnapshotField 指明采集到的四份载荷中的哪一份。
type LogSnapshotField string

const (
	LogSnapshotDownstreamRequest  LogSnapshotField = "downstream_request"
	LogSnapshotUpstreamRequest    LogSnapshotField = "upstream_request"
	LogSnapshotUpstreamResponse   LogSnapshotField = "upstream_response"
	LogSnapshotDownstreamResponse LogSnapshotField = "downstream_response"
)

// ParseLogSnapshotField 把 URL 里的一段对应到字段，认不出时 ok=false。
func ParseLogSnapshotField(name string) (LogSnapshotField, bool) {
	switch field := LogSnapshotField(name); field {
	case LogSnapshotDownstreamRequest, LogSnapshotUpstreamRequest,
		LogSnapshotUpstreamResponse, LogSnapshotDownstreamResponse:
		return field, true
	}
	return "", false
}

// snapshotSlots 给出每个字段在正文记录里的位置。
var snapshotSlots = map[LogSnapshotField]int{
	LogSnapshotDownstreamRequest:  logbody.SlotDownstreamRequest,
	LogSnapshotUpstreamRequest:    logbody.SlotUpstreamRequest,
	LogSnapshotUpstreamResponse:   logbody.SlotUpstreamResponse,
	LogSnapshotDownstreamResponse: logbody.SlotDownstreamResponse,
}

// GetLogSnapshot 返回一份采集到的载荷，日志不存在时 ok=false。日志在、但没有这
// 份载荷时，算找到，快照为 nil。
//
// 控制台打开一条日志时已经有了元数据，载荷是看到哪份才取哪份，所以这里只读那
// 一份需要的块，不读全部四份正文。
func GetLogSnapshot(ctx context.Context, database *sql.DB, logID int64, field LogSnapshotField) (json.RawMessage, bool, error) {
	slot, ok := snapshotSlots[field]
	if !ok {
		return nil, false, apperr.BadRequest("unknown snapshot field")
	}
	snapshots, found, err := loadLogSnapshots(ctx, database, logID, slot)
	if err != nil || !found {
		return nil, found, err
	}
	return snapshots[slot], true, nil
}

// topRanking 是对窗口内统计数据的一种排行：按 key 分组，按 metric 排序。渠道按
// upstream_id 分组，改过名或重名的渠道不会混在一起；模型按发往上游的名称分组。
type topRanking struct {
	// key 是排行所依据的统计列，空值不计。
	key, keyEmpty string
	// name 是显示的名称；metric 是排行所计的量。
	name, metric string
	// latency 附加平均耗时和错误率（模型的请求数排行用）。exposeID 把
	// upstream_id 作为 id 返回（渠道排行用）。
	latency, exposeID bool
}

// channelNameAggregate 优先用渠道存下的名称，没有则用 "#<id>"。
const channelNameAggregate = "MAX(CASE WHEN upstream_name <> '' THEN upstream_name ELSE '#' || upstream_id END)"

// topRankings：模型按请求数排，渠道按接到的全部尝试排，token 排行则按花掉的全部
// token 排。
var topRankings = [4]topRanking{
	{key: "model", keyEmpty: "''", name: "MAX(model)", metric: "SUM(requests)", latency: true},
	{key: "upstream_id", keyEmpty: "0", name: channelNameAggregate, metric: "SUM(attempts)", exposeID: true},
	{key: "model", keyEmpty: "''", name: "MAX(model)", metric: "SUM(total_tokens)"},
	{key: "upstream_id", keyEmpty: "0", name: channelNameAggregate, metric: "SUM(total_tokens)", exposeID: true},
}

// TopLogStats 按请求数和 token 用量给模型和渠道排行。
func TopLogStats(ctx context.Context, database *sql.DB, window LogTopWindow, limit int64) (models.RequestLogTopStatsOut, error) {
	return topLogStats(ctx, database, window, "", "", limit)
}

// TopLogStatsRange 在调用方算好的窗口内给日志排行：自定义区间，或者从管理员当地
// 零点开始的「今天」。
func TopLogStatsRange(ctx context.Context, database *sql.DB, window LogTopWindow,
	startAt, endAt string, limit int64) (models.RequestLogTopStatsOut, error) {
	return topLogStats(ctx, database, window, startAt, endAt, limit)
}

// TopLogStatsCustom 在 UTC 半开区间 [startAt, endAt) 内给日志排行。
func TopLogStatsCustom(ctx context.Context, database *sql.DB, startAt, endAt string,
	limit int64) (models.RequestLogTopStatsOut, error) {
	return topLogStats(ctx, database, LogTopWindowCustom, startAt, endAt, limit)
}

// topLogStats 对窗口里的整小时读 stats_hourly，两端不足一小时的部分读日志。
func topLogStats(ctx context.Context, database *sql.DB, window LogTopWindow,
	startAt, endAt string, limit int64) (models.RequestLogTopStatsOut, error) {
	limit = min(max(limit, 1), 20)
	span, err := resolveStatsSpan(window, startAt, endAt, time.Now())
	if err != nil {
		return models.RequestLogTopStatsOut{}, err
	}

	var rankings [4][]models.RequestLogTopItemOut
	for i, ranking := range topRankings {
		items, err := topItems(ctx, database, span, ranking, limit)
		if err != nil {
			return models.RequestLogTopStatsOut{}, err
		}
		rankings[i] = items
	}

	return models.RequestLogTopStatsOut{
		Window:        window.QueryValue(),
		Models:        rankings[0],
		Channels:      rankings[1],
		ModelTokens:   rankings[2],
		ChannelTokens: rankings[3],
	}, nil
}

func topItems(ctx context.Context, database *sql.DB, span statsSpan, ranking topRanking,
	limit int64) ([]models.RequestLogTopItemOut, error) {
	id := "NULL"
	if ranking.exposeID {
		id = "upstream_id"
	}
	latency := ""
	if ranking.latency {
		latency = `, SUM(duration_sum) * 1.0 / NULLIF(SUM(duration_count), 0),
            SUM(errors) * 1.0 / NULLIF(SUM(requests), 0)`
	}
	source, args := statsFacts(span)
	query := fmt.Sprintf(`SELECT %s AS name, %s AS count, %s%s
        FROM %s WHERE %s <> %s
        GROUP BY %s HAVING count > 0
        ORDER BY count DESC, name COLLATE NOCASE ASC LIMIT ?`,
		ranking.name, ranking.metric, id, latency, source, ranking.key, ranking.keyEmpty, ranking.key)

	rows, err := database.QueryContext(ctx, query, append(args, limit)...)
	if err != nil {
		return nil, apperr.Database(err)
	}
	defer rows.Close()

	items := []models.RequestLogTopItemOut{}
	for rows.Next() {
		var item models.RequestLogTopItemOut
		var upstreamID sql.NullInt64
		var avgDuration, errorRate sql.NullFloat64
		destination := []any{&item.Name, &item.Count, &upstreamID}
		if ranking.latency {
			destination = append(destination, &avgDuration, &errorRate)
		}
		if err := rows.Scan(destination...); err != nil {
			return nil, apperr.Database(err)
		}
		if upstreamID.Valid {
			value := upstreamID.Int64
			item.ID = &value
		}
		if avgDuration.Valid {
			value := avgDuration.Float64
			item.AvgDurationMs = &value
		}
		if errorRate.Valid {
			value := errorRate.Float64
			item.ErrorRate = &value
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Database(err)
	}
	return items, nil
}

// CleanupMetricsRecorder 是日志清理要用到的那部分指标上报接口。
type CleanupMetricsRecorder interface {
	RecordSlowDBOperation()
	RecordCleanupBatch(rowsCleared uint64)
}

// ClearOldLogBodies 清掉最新 keepCount 行之外的正文，分成有上限的小批执行，写锁
// 不会占太久。
func ClearOldLogBodies(ctx context.Context, database *sql.DB, keepCount int64,
	recorder CleanupMetricsRecorder) (uint64, error) {
	var totalAffected uint64
	for {
		batchStartedAt := time.Now()
		affected, err := clearOldLogBodiesBatch(ctx, database, keepCount, logBodyCleanupBatchSize)
		if err != nil {
			return totalAffected, err
		}
		if recorder != nil {
			if time.Since(batchStartedAt) >= slowDBOperationThreshold {
				recorder.RecordSlowDBOperation()
			}
			recorder.RecordCleanupBatch(affected)
		}
		totalAffected += affected

		if affected == 0 || affected < uint64(logBodyCleanupBatchSize) {
			return totalAffected, nil
		}

		select {
		case <-ctx.Done():
			// 这是关停，不是做完。照实上报，清理流程才不会把没做完的一次记为成功。
			return totalAffected, ctx.Err()
		case <-time.After(logBodyCleanupBatchPause):
		}
	}
}

// clearOldLogBodiesBatch 在最新的 keepCount 行之外，从最旧的开始，清掉最多
// batchSize 行还留着的正文。
//
// 窗口按 id 在部分索引上数，这个索引只含仍有正文的行：其中第 keepCount 新的
// 那一行是阈值，比它旧的都要清。清掉一行的正文就是删除它的正文记录，等
// CollectLogChunks 回收了只有它列过的块，空间才释放；元数据保留。
func clearOldLogBodiesBatch(ctx context.Context, database *sql.DB, keepCount, batchSize int64) (uint64, error) {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return 0, apperr.Database(err)
	}
	defer tx.Rollback()

	var threshold int64
	err = tx.QueryRowContext(ctx, `SELECT request_log_id FROM request_log_snapshots
       WHERE bodies_cleared = 0
       ORDER BY request_log_id DESC
       LIMIT 1 OFFSET ?`, keepCount-1).Scan(&threshold)
	if errors.Is(err, sql.ErrNoRows) {
		// 行数还不到窗口的大小。
		return 0, nil
	}
	if err != nil {
		return 0, apperr.Database(err)
	}

	var first, last, count int64
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(MIN(request_log_id), 0),
              COALESCE(MAX(request_log_id), 0), COUNT(*)
       FROM (SELECT request_log_id FROM request_log_snapshots
             WHERE bodies_cleared = 0 AND request_log_id < ?
             ORDER BY request_log_id
             LIMIT ?)`, threshold, batchSize).Scan(&first, &last, &count)
	if err != nil {
		return 0, apperr.Database(err)
	}
	if count == 0 {
		return 0, nil
	}

	// [first, last] 里的每一行都低于阈值，按范围删除不多不少。
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM request_log_bodies WHERE request_log_id BETWEEN ? AND ?", first, last); err != nil {
		return 0, apperr.Database(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE request_log_snapshots SET bodies_cleared = 1
       WHERE bodies_cleared = 0 AND request_log_id BETWEEN ? AND ?`, first, last); err != nil {
		return 0, apperr.Database(err)
	}
	if err := tx.Commit(); err != nil {
		return 0, apperr.Database(err)
	}
	return uint64(count), nil
}

// ReclaimFreePages 在启用增量 auto-vacuum 时，把 SQLite 的空闲页还给文件系统。
//
// 已有的库从 NONE 改成 INCREMENTAL 之后，要做一次完整的 VACUUM 才生效；在那之前
// 这里什么都不做，可以放心调用。
func ReclaimFreePages(ctx context.Context, database *sql.DB, maxPages uint32) (uint64, error) {
	if maxPages == 0 {
		return 0, nil
	}

	var autoVacuum int64
	if err := database.QueryRowContext(ctx, "PRAGMA auto_vacuum").Scan(&autoVacuum); err != nil {
		return 0, apperr.Database(err)
	}
	if autoVacuum != 2 {
		return 0, nil
	}

	var before int64
	if err := database.QueryRowContext(ctx, "PRAGMA freelist_count").Scan(&before); err != nil {
		return 0, apperr.Database(err)
	}
	if before == 0 {
		return 0, nil
	}

	if _, err := database.ExecContext(ctx, fmt.Sprintf("PRAGMA incremental_vacuum(%d)", maxPages)); err != nil {
		return 0, apperr.Database(err)
	}

	var after int64
	if err := database.QueryRowContext(ctx, "PRAGMA freelist_count").Scan(&after); err != nil {
		return 0, apperr.Database(err)
	}
	if after > before {
		return 0, nil
	}
	return uint64(before - after), nil
}

// DeleteOldLogs 分批删除超过保留期的日志，每批有上限。
//
// 原先用一条语句删完所有过期日志，删多久就占多久写锁，而积压多少行不由网关控制：
// 第一次启用保留期，或者从十年缩到一周，所有行会一次涌来。这期间每个代理请求的
// 日志写入，连同它带的额度累加，都排在后面等。分批之后，单个事务挡住它们的时间
// 有了上限；代价是要好几个事务才删完，但没有什么依赖一次删完。
//
// 载荷行通过 ON DELETE CASCADE 随父行一起删除，所以这里只写父表。
func DeleteOldLogs(ctx context.Context, database *sql.DB, retentionDays int64) error {
	for {
		affected, err := deleteOldLogsBatch(ctx, database, retentionDays, logDeleteBatchSize)
		if err != nil {
			return err
		}
		if affected < logDeleteBatchSize {
			return nil
		}

		// 两批之间让出写锁，代理请求的日志就不用等整个清理结束。取消要上报：
		// 原先当成做完了，调用方接着跑后面的查询，查询又因取消而失败，关停就
		// 记成了清理错误。
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(logDeleteBatchPause):
		}
	}
}

// deleteOldLogsBatch 删除最多 batchSize 行过期日志，返回删了几行。
func deleteOldLogsBatch(ctx context.Context, database *sql.DB,
	retentionDays, batchSize int64) (int64, error) {
	result, err := database.ExecContext(ctx, `DELETE FROM request_logs
       WHERE id IN (
           SELECT id FROM request_logs
           WHERE created_at < datetime('now', '-' || ? || ' days')
           LIMIT ?
       )`, retentionDays, batchSize)
	if err != nil {
		return 0, apperr.Database(err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return 0, apperr.Database(err)
	}
	return affected, nil
}

// LogAttempts 列出 logID 所属请求的各行，从旧到新，包括它自己。只尝试过一次的
// 请求，以及不经代理路径写入的行，没有可列的。
func LogAttempts(ctx context.Context, database *sql.DB, logID int64) ([]models.RequestLogOut, error) {
	var requestID sql.NullInt64
	err := database.QueryRowContext(ctx,
		"SELECT request_id FROM request_logs WHERE id = ?", logID).Scan(&requestID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !requestID.Valid) {
		return []models.RequestLogOut{}, nil
	}
	if err != nil {
		return nil, apperr.Database(err)
	}

	attempts, err := requestAttempts(ctx, database, requestID.Int64)
	if err != nil || len(attempts) > 1 {
		return attempts, err
	}
	return []models.RequestLogOut{}, nil
}

// requestAttempts 按写入顺序列出一个请求的各行：先是失败的尝试，最后是记录请求
// 结局的那一行。
func requestAttempts(ctx context.Context, database *sql.DB, requestID int64) ([]models.RequestLogOut, error) {
	rows, err := database.QueryContext(ctx, "SELECT "+logListColumns+
		" FROM request_logs WHERE request_id = ? ORDER BY id LIMIT 50", requestID)
	if err != nil {
		return nil, apperr.Database(err)
	}
	defer rows.Close()

	attempts := []models.RequestLogOut{}
	for rows.Next() {
		attempt, err := scanLogListRow(rows)
		if err != nil {
			return nil, apperr.Database(err)
		}
		attempts = append(attempts, attempt)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Database(err)
	}
	return attempts, nil
}

func nullStringPtr(value sql.NullString) *string {
	if !value.Valid {
		return nil
	}
	return &value.String
}

func nullInt64Ptr(value sql.NullInt64) *int64 {
	if !value.Valid {
		return nil
	}
	return &value.Int64
}

func nullInt32Ptr(value sql.NullInt64) *int32 {
	if !value.Valid {
		return nil
	}
	converted := int32(value.Int64)
	return &converted
}
