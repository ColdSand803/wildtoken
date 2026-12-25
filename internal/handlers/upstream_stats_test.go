package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/liguangsheng/wildtoken/internal/db"
)

// bulkStatsResponse 对应卡片视图读取的响应结构。
type bulkStatsResponse struct {
	Stats map[string]struct {
		Sparkline []struct {
			Bucket string `json:"bucket"`
			Count  int64  `json:"count"`
		} `json:"sparkline"`
		TotalRequests  int64   `json:"totalRequests"`
		CacheHitRate   float64 `json:"cacheHitRate"`
		AvgTokensPer1M float64 `json:"avgTokensPer1M"`
	} `json:"stats"`
}

// TestBulkChannelStatsGroupsPerChannel 给两个渠道写入日志，检查批量接口的一次
// 响应里，各渠道的合计各归各的：卡片视图整个网格只发一个请求，这里分组一错，每
// 张卡片都会显示同样的数字。
func TestBulkChannelStatsGroupsPerChannel(t *testing.T) {
	state := upstreamTestState(t)

	// request_logs.upstream_id 有指向 upstreams 的外键。
	if _, err := state.DB.Exec(`
		INSERT INTO upstreams (id, name, base_url) VALUES
			(1, 'stats-a', 'https://a.example.com'),
			(2, 'stats-b', 'https://b.example.com')
	`); err != nil {
		t.Fatalf("seed upstreams: %v", err)
	}

	// 渠道 1：两个近期请求，都在走势图的 6 小时窗口内，输入 token 有一半来自
	// 缓存。渠道 2：一个较早的请求，在窗口之外；累计值仍要算上它，走势图不能算。
	_, err := state.DB.Exec(`
		INSERT INTO request_logs
			(created_at, method, path, client_type, upstream_id,
			 prompt_tokens, prompt_cached_tokens, total_tokens)
		VALUES
			(datetime('now', '-10 minutes'), 'POST', '/v1/chat', 'test', 1, 100, 50, 150),
			(datetime('now', '-40 minutes'), 'POST', '/v1/chat', 'test', 1, 100, 50, 250),
			(datetime('now', '-2 days'),     'POST', '/v1/chat', 'test', 2, 300, 0,  400),
			(datetime('now', '-5 minutes'),  'POST', '/v1/chat', 'test', NULL, 10, 0, 20)
	`)
	if err != nil {
		t.Fatalf("seed logs: %v", err)
	}
	// 这些行是手工插入的，所以要像日志写入器那样记入 stats_hourly。
	if err := db.AddStats(context.Background(), state.DB, 1, 4); err != nil {
		t.Fatalf("add stats: %v", err)
	}

	// 按真实路由的方式挂载，证明静态的 /stats 路径优先于带参数的 /{id} 路由。
	router := chi.NewRouter()
	router.Get("/api/admin/upstreams/{id}", AdminGetUpstream(state))
	router.Get("/api/admin/upstreams/stats", AdminGetUpstreamsStats(state))

	request := httptest.NewRequest(http.MethodGet, "/api/admin/upstreams/stats", nil)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("bulk stats returned %d: %s", recorder.Code, recorder.Body.String())
	}
	var payload bulkStatsResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode: %v", err)
	}

	first, ok := payload.Stats["1"]
	if !ok {
		t.Fatalf("channel 1 missing from response: %s", recorder.Body.String())
	}
	if first.TotalRequests != 2 {
		t.Errorf("channel 1 totalRequests = %d, want 2", first.TotalRequests)
	}
	if first.CacheHitRate != 50 {
		t.Errorf("channel 1 cacheHitRate = %v, want 50", first.CacheHitRate)
	}
	// (150+250)/2 个请求 × 1000 = 每千次请求 200000 token。
	if first.AvgTokensPer1M != 200000 {
		t.Errorf("channel 1 avgTokensPer1M = %v, want 200000", first.AvgTokensPer1M)
	}
	var sparklineTotal int64
	for _, point := range first.Sparkline {
		sparklineTotal += point.Count
	}
	if sparklineTotal != 2 {
		t.Errorf("channel 1 sparkline counts sum = %d, want 2", sparklineTotal)
	}

	second, ok := payload.Stats["2"]
	if !ok {
		t.Fatalf("channel 2 missing from response: %s", recorder.Body.String())
	}
	if second.TotalRequests != 1 {
		t.Errorf("channel 2 totalRequests = %d, want 1", second.TotalRequests)
	}
	if len(second.Sparkline) != 0 {
		t.Errorf("channel 2 sparkline has %d buckets, want 0 (row is outside 6h)", len(second.Sparkline))
	}
	if second.CacheHitRate != 0 {
		t.Errorf("channel 2 cacheHitRate = %v, want 0", second.CacheHitRate)
	}

	// upstream_id 为 NULL 的行，不能凭空多出一个渠道。
	if len(payload.Stats) != 2 {
		t.Errorf("response has %d channels, want 2", len(payload.Stats))
	}
}
