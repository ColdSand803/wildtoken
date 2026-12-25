package db

import (
	"context"
	"testing"
	"time"
)

// TestLogOverviewAggregatesTheSelectedWindow 守住看板的一次改动：从「最近加载的
// 约 200 条日志」改为按时间范围做 SQL 聚合。KPI 卡片、状态分类和延迟序列都必须
// 遵守所选窗口，错误的口径也固定下来：没有状态码，或不是 2xx；客户端断开的
// 499 另算。
func TestLogOverviewAggregatesTheSelectedWindow(t *testing.T) {
	database := memoryDB(t)
	ctx := context.Background()

	// 1d 窗口内有四行：带耗时的 2xx、带耗时的 5xx、没有耗时的 4xx，和始终没有
	// 状态码的一行。-30h 那行只该算进 1d 窗口的上一周期，-10 天那条旧的 2xx 只
	// 该算进 "all" 窗口。
	if _, err := database.Exec(`INSERT INTO request_logs
	        (created_at, method, path, client_type, stream, status_code, duration_ms)
	    VALUES
	        (datetime('now', '-10 minutes'), 'POST', '/v1/chat', 'test', 0, 200, 1000),
	        (datetime('now', '-2 hours'),    'POST', '/v1/chat', 'test', 0, 502, 3000),
	        (datetime('now', '-3 hours'),    'POST', '/v1/chat', 'test', 0, 404, NULL),
	        (datetime('now', '-4 hours'),    'POST', '/v1/chat', 'test', 0, NULL, NULL),
	        (datetime('now', '-30 hours'),   'POST', '/v1/chat', 'test', 0, 200, 700),
	        (datetime('now', '-10 days'),    'POST', '/v1/chat', 'test', 0, 200, 500)`); err != nil {
		t.Fatalf("seed logs: %v", err)
	}

	rebuildStats(t, database)
	day, err := LogOverview(ctx, database, LogTopWindowOneDay, "", "", 0)
	if err != nil {
		t.Fatalf("1d overview: %v", err)
	}
	if day.TotalRequests != 4 {
		t.Errorf("1d total = %d, want 4", day.TotalRequests)
	}
	// 502、404 和没有状态码的算错误，200 不算。
	if day.ErrorRequests != 3 {
		t.Errorf("1d errors = %d, want 3", day.ErrorRequests)
	}
	if day.Status2xx != 1 || day.Status4xx != 1 || day.Status5xx != 1 || day.StatusOther != 1 {
		t.Errorf("1d status buckets = %d/%d/%d/%d, want 1/1/1/1",
			day.Status2xx, day.Status4xx, day.Status5xx, day.StatusOther)
	}
	if day.DurationCount != 2 {
		t.Errorf("1d duration count = %d, want 2", day.DurationCount)
	}
	if day.AvgDurationMs != 2000 {
		t.Errorf("1d avg duration = %v, want 2000", day.AvgDurationMs)
	}
	if day.MinDurationMs != 1000 || day.MaxDurationMs != 3000 {
		t.Errorf("1d duration range = %d–%d, want 1000–3000", day.MinDurationMs, day.MaxDurationMs)
	}
	// 跨度 24h，目标 40 个桶，向上取到每小时一桶。
	if day.BucketSeconds != 3600 {
		t.Errorf("1d bucket = %ds, want 3600", day.BucketSeconds)
	}
	var latencyRows int64
	for _, bucket := range day.LatencySeries {
		latencyRows += bucket.Count
	}
	// 只有带耗时的行才进延迟序列。
	if latencyRows != 2 {
		t.Errorf("1d latency series rows = %d, want 2", latencyRows)
	}
	// 请求量序列统计所有行，没有耗时的也算。
	var requestRows int64
	for _, bucket := range day.RequestSeries {
		requestRows += bucket.Count
	}
	if requestRows != 4 {
		t.Errorf("1d request series rows = %d, want 4", requestRows)
	}
	// 1d 窗口的上一周期 [-48h, -24h) 里正好只有 -30h 那一行（状态码 200）。
	if day.PreviousTotal == nil || *day.PreviousTotal != 1 {
		t.Errorf("1d previous total = %v, want 1", day.PreviousTotal)
	}
	if day.PreviousStatus == nil || day.PreviousStatus.Status2xx != 1 ||
		day.PreviousStatus.Status4xx != 0 || day.PreviousStatus.Status5xx != 0 ||
		day.PreviousStatus.StatusOther != 0 {
		t.Errorf("1d previous status = %+v, want 1/0/0/0", day.PreviousStatus)
	}
	// 序列带有每个桶的错误数：502、404 和没有状态码的。
	var seriesErrors int64
	for _, bucket := range day.RequestSeries {
		seriesErrors += bucket.Errors
	}
	if seriesErrors != 3 {
		t.Errorf("1d series errors = %d, want 3", seriesErrors)
	}

	all, err := LogOverview(ctx, database, LogTopWindowAll, "", "", 0)
	if err != nil {
		t.Fatalf("all overview: %v", err)
	}
	if all.TotalRequests != 6 {
		t.Errorf("all total = %d, want 6", all.TotalRequests)
	}
	// 「全部」没有可对比的上一周期。
	if all.PreviousTotal != nil {
		t.Errorf("all previous total = %v, want nil", *all.PreviousTotal)
	}

	// 自定义窗口覆盖最近两天，不能算进 -10d 那行。
	end := time.Now().UTC().AddDate(0, 0, 1).Format("2006-01-02 15:04:05")
	start := time.Now().UTC().AddDate(0, 0, -2).Format("2006-01-02 15:04:05")
	custom, err := LogOverview(ctx, database, LogTopWindowCustom, start, end, 0)
	if err != nil {
		t.Fatalf("custom overview: %v", err)
	}
	if custom.TotalRequests != 5 {
		t.Errorf("custom total = %d, want 5", custom.TotalRequests)
	}
	if custom.BucketSeconds <= 0 {
		t.Errorf("custom bucket = %d, want positive", custom.BucketSeconds)
	}
	// 前面等长的区间 [-5d, -2d) 里什么都没有。
	if custom.PreviousTotal == nil || *custom.PreviousTotal != 0 {
		t.Errorf("custom previous total = %v, want 0", custom.PreviousTotal)
	}
}

// TestLogOverviewSurvivesAnEmptyTable 守住 "all" 窗口算不出跨度时的兜底：一条
// 日志都没有时，序列应为空而不是报错，桶宽退回最小一档。
func TestLogOverviewSurvivesAnEmptyTable(t *testing.T) {
	database := memoryDB(t)

	out, err := LogOverview(context.Background(), database, LogTopWindowAll, "", "", 0)
	if err != nil {
		t.Fatalf("overview on empty table: %v", err)
	}
	if out.TotalRequests != 0 || len(out.LatencySeries) != 0 {
		t.Errorf("empty table produced totals %d / %d series rows",
			out.TotalRequests, len(out.LatencySeries))
	}
	if out.BucketSeconds != latencyBucketSteps[0] {
		t.Errorf("empty-table bucket = %d, want smallest step %d",
			out.BucketSeconds, latencyBucketSteps[0])
	}
}

// 算分位数时会把窗口再读一遍，这时窗口可能已经滑过计数时看到的所有行。没有数据
// 可排时，不能去取空切片的元素。
func TestLatencyQuantilesSurviveAWindowThatEmptiedSinceTheCount(t *testing.T) {
	database := memoryDB(t)
	out := LogOverviewOut{DurationCount: 1, BucketSeconds: latencyBucketSteps[0]}
	if err := fillLatencyQuantiles(context.Background(), database, &out, "1 = 1", nil, 0); err != nil {
		t.Fatalf("quantiles over an emptied window: %v", err)
	}
	if out.P50DurationMs != nil {
		t.Error("quantiles were reported for an empty window")
	}
}

// 按天分桶时，一天从管理员当地的零点算起。以前按 UTC 对齐，UTC+8 的管理员看到的
// 每一天都在早上八点换日。
func TestOverviewBucketsFollowTheOperatorsMidnight(t *testing.T) {
	database := memoryDB(t)
	if _, err := database.Exec(`INSERT INTO request_logs
        (created_at, method, path, client_type, stream, status_code, duration_ms) VALUES
        (datetime('now', '-2 days'), 'POST', 'r', 'codex', 0, 200, 10),
        (datetime('now', '-5 days'), 'POST', 'r', 'codex', 0, 200, 30)`); err != nil {
		t.Fatal(err)
	}

	const offset = 8 * 3600
	rebuildStats(t, database)
	out, err := LogOverview(context.Background(), database, LogTopWindowThirtyDays, "", "", offset)
	if err != nil {
		t.Fatal(err)
	}
	if out.BucketSeconds != 86400 {
		t.Fatalf("bucket = %d, want daily", out.BucketSeconds)
	}
	for _, bucket := range out.RequestSeries {
		if (bucket.BucketEpoch+offset)%86400 != 0 {
			t.Errorf("bucket %d does not start at a UTC+8 midnight", bucket.BucketEpoch)
		}
	}
	for _, bucket := range out.LatencySeries {
		if (bucket.BucketEpoch+offset)%86400 != 0 || bucket.P50Ms == nil {
			t.Errorf("latency bucket %d is misaligned or lost its quantiles", bucket.BucketEpoch)
		}
	}
}

// "today" 可以从调用方按管理员时区算出的零点开始，对比的是昨天零点到同一时刻。
func TestTodayCanStartAtTheOperatorsMidnight(t *testing.T) {
	database := memoryDB(t)
	if _, err := database.Exec(`INSERT INTO request_logs
        (created_at, method, path, client_type, stream, status_code) VALUES
        (datetime('now', '-2 hours'), 'POST', 'r', 'codex', 0, 200),
        (datetime('now', '-25 hours'), 'POST', 'r', 'codex', 0, 200),
        (datetime('now', '-30 hours'), 'POST', 'r', 'codex', 0, 200)`); err != nil {
		t.Fatal(err)
	}
	var startAt string
	if err := database.QueryRow("SELECT datetime('now', '-3 hours')").Scan(&startAt); err != nil {
		t.Fatal(err)
	}

	rebuildStats(t, database)
	out, err := LogOverview(context.Background(), database, LogTopWindowToday, startAt, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if out.TotalRequests != 1 {
		t.Errorf("today counted %d rows, want the one since the given midnight", out.TotalRequests)
	}
	if out.PreviousTotal == nil || *out.PreviousTotal != 1 {
		t.Errorf("previous = %v, want the one row from yesterday's same span", out.PreviousTotal)
	}
}
