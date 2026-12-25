package proxy

import (
	"context"
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/liguangsheng/wildtoken/internal/db"
	"github.com/liguangsheng/wildtoken/internal/metrics"
	"github.com/liguangsheng/wildtoken/internal/models"
	"github.com/liguangsheng/wildtoken/internal/quota"
)

// proxyHarness 接好转发一个请求所需的依赖。
type proxyHarness struct {
	deps     Deps
	database *sql.DB
	metrics  *metrics.Runtime
}

func newProxyHarness(t *testing.T) *proxyHarness {
	t.Helper()
	database, err := sql.Open("sqlite", "file:"+t.Name()+"?mode=memory&cache=shared")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	database.SetMaxOpenConns(1)
	t.Cleanup(func() { database.Close() })
	if err := db.Init(context.Background(), database); err != nil {
		t.Fatalf("init: %v", err)
	}

	runtimeMetrics := metrics.New()
	ctx, cancel := context.WithCancel(context.Background())
	writer := NewLogWriter(ctx, database, runtimeMetrics, 64, quota.NewTracker())
	t.Cleanup(func() {
		writer.Close()
		cancel()
	})

	return &proxyHarness{
		deps: Deps{
			HTTPClient:     &http.Client{},
			AutoWeight:     NewAutoWeightManager(),
			Metrics:        runtimeMetrics,
			LogWriter:      writer,
			DefaultTimeout: 30 * time.Second,
		},
		database: database,
		metrics:  runtimeMetrics,
	}
}

func (h *proxyHarness) waitForLogs(t *testing.T, want int64) {
	t.Helper()
	h.deps.LogWriter.Close()

	var count int64
	if err := h.database.QueryRow("SELECT COUNT(*) FROM request_logs").Scan(&count); err != nil {
		t.Fatalf("count logs: %v", err)
	}
	if count != want {
		t.Fatalf("wrote %d logs, want %d", count, want)
	}
}

// registerUpstream 插入渠道行，请求日志的外键要用到它。
func (h *proxyHarness) registerUpstream(t *testing.T, upstream *models.UpstreamRow) {
	t.Helper()
	_, err := h.database.Exec(
		"INSERT INTO upstreams (id, name, base_url) VALUES (?, ?, ?)",
		upstream.ID, upstream.Name, upstream.BaseURL)
	if err != nil {
		t.Fatalf("register upstream: %v", err)
	}

	// request_logs 还引用 api_tokens，所以调用方的令牌也得存在。
	_, err = h.database.Exec(`INSERT INTO api_tokens (id, name, token, token_hash, token_preview)
        VALUES (1, 'client', 'digest', 'digest', '…') ON CONFLICT(id) DO NOTHING`)
	if err != nil {
		t.Fatalf("register token: %v", err)
	}
}

func testRequestContext() RequestContext {
	return RequestContext{
		DownstreamTokenID:   1,
		DownstreamTokenName: "client",
		ClientType:          "codex",
		Method:              http.MethodPost,
		Path:                "responses",
		LogBodyMaxBytes:     200000,
	}
}

func TestChannelOverridesReachTheUpstreamOnTheWire(t *testing.T) {
	received := make(chan http.Header, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- r.Header.Clone()
		w.Header().Set("content-type", "application/json")
		w.Write([]byte(`{"ok":true}`))
	}))
	defer server.Close()

	harness := newProxyHarness(t)
	key := "upstream-secret"
	upstream := models.UpstreamRow{
		ID: 1, Name: "channel", BaseURL: server.URL, APIKey: &key,
		ExtraHeaders: `{"X-API-Key":"overridden-upstream-key","Anthropic-Version":"2025-01-01",` +
			`"User-Agent":"channel-agent","X-Client-Request":"{client_header:X-Request-Id}"}`,
		AutoWeightEnabled: 1, Enabled: 1,
	}

	harness.registerUpstream(t, &upstream)

	downstream := http.Header{}
	downstream.Set("x-request-id", "request-456")
	downstream.Set("authorization", "Bearer downstream-secret")

	requestCtx := testRequestContext()
	requestCtx.Path = "messages"
	prepared, err := PrepareRequest(downstream, &upstream, requestCtx.Method,
		requestCtx.Path, "", nil, []byte(`{"model":"m"}`), requestCtx.LogBodyMaxBytes)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}

	response, err := ProxyRequest(context.Background(), harness.deps, testPolicy(),
		&upstream, requestCtx, prepared)
	if err != nil {
		t.Fatalf("proxy: %v", err)
	}
	io.Copy(io.Discard, response.Body)
	response.Body.Close()

	if response.Status != http.StatusOK {
		t.Errorf("status = %d, want 200", response.Status)
	}

	headers := <-received
	for name, want := range map[string]string{
		"X-Api-Key":         "overridden-upstream-key",
		"Anthropic-Version": "2025-01-01",
		"User-Agent":        "channel-agent",
		"X-Client-Request":  "request-456",
		"Accept-Encoding":   "identity",
	} {
		if got := headers.Get(name); got != want {
			t.Errorf("upstream %s = %q, want %q", name, got, want)
		}
	}
	// 下游凭证绝不会到达上游。
	if got := headers.Get("Authorization"); got != "" {
		t.Errorf("the downstream authorization was forwarded: %q", got)
	}

	harness.waitForLogs(t, 1)
}

func TestNonSuccessResponsesAreLoggedWithoutDisablingTheChannel(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		w.Write([]byte(`{"error":{"message":"slow down"}}`))
	}))
	defer server.Close()

	harness := newProxyHarness(t)
	upstream := models.UpstreamRow{
		ID: 1, Name: "channel", BaseURL: server.URL,
		ExtraHeaders: "{}", AutoWeightEnabled: 1, Enabled: 1, Weight: 100,
	}
	harness.registerUpstream(t, &upstream)

	requestCtx := testRequestContext()
	prepared, err := PrepareRequest(http.Header{}, &upstream, requestCtx.Method,
		requestCtx.Path, "", nil, []byte(`{"model":"m"}`), requestCtx.LogBodyMaxBytes)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}

	response, err := ProxyRequest(context.Background(), harness.deps, testPolicy(),
		&upstream, requestCtx, prepared)
	if err != nil {
		t.Fatalf("proxy: %v", err)
	}
	io.Copy(io.Discard, response.Body)
	response.Body.Close()

	// 上游拒绝的请求原样返回给调用方，不转成错误。
	if response.Status != http.StatusTooManyRequests {
		t.Errorf("status = %d, want 429", response.Status)
	}

	// 健康分会降，但渠道仍然启用；只有管理员才能关掉渠道。
	snapshot := harness.deps.AutoWeight.Snapshot(upstream.ID, upstream.Weight, true, testPolicy())
	if snapshot.Score >= MaxHealthScore {
		t.Errorf("health score = %d, want it reduced by the failure", snapshot.Score)
	}

	harness.waitForLogs(t, 1)
	var statusCode int64
	if err := harness.database.QueryRow(
		"SELECT status_code FROM request_logs WHERE id = 1").Scan(&statusCode); err != nil {
		t.Fatalf("read status: %v", err)
	}
	if statusCode != http.StatusTooManyRequests {
		t.Errorf("logged status = %d, want 429", statusCode)
	}
}

func TestStreamingResponseLogsUsageAfterTheStreamCompletes(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		w.Write([]byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
		w.Write([]byte("data: {\"type\":\"response.completed\",\"response\":{\"usage\":" +
			"{\"input_tokens\":10,\"output_tokens\":5,\"total_tokens\":15}}}\n\n"))
	}))
	defer server.Close()

	harness := newProxyHarness(t)
	upstream := models.UpstreamRow{
		ID: 1, Name: "channel", BaseURL: server.URL,
		ExtraHeaders: "{}", AutoWeightEnabled: 1, Enabled: 1, Weight: 100,
	}
	harness.registerUpstream(t, &upstream)

	requestCtx := testRequestContext()
	prepared, err := PrepareRequest(http.Header{}, &upstream, requestCtx.Method,
		requestCtx.Path, "", nil, []byte(`{"model":"m","stream":true}`),
		requestCtx.LogBodyMaxBytes)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}

	response, err := ProxyRequest(context.Background(), harness.deps, testPolicy(),
		&upstream, requestCtx, prepared)
	if err != nil {
		t.Fatalf("proxy: %v", err)
	}
	if !IsSSEContentType(response.Headers["content-type"]) {
		t.Fatalf("content type = %q, want a stream", response.Headers["content-type"])
	}

	// 把流读完再关闭。日志在读到终止事件时就会写出，不等关闭。
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read stream: %v", err)
	}
	response.Body.Close()
	if len(body) == 0 {
		t.Error("the stream forwarded no bytes downstream")
	}

	harness.waitForLogs(t, 1)

	var stream, statusCode, promptTokens, completionTokens, totalTokens int64
	err = harness.database.QueryRow(`SELECT stream, status_code, prompt_tokens,
        completion_tokens, total_tokens FROM request_logs WHERE id = 1`).
		Scan(&stream, &statusCode, &promptTokens, &completionTokens, &totalTokens)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	if stream != 1 || statusCode != http.StatusOK {
		t.Errorf("stream=%d status=%d, want 1 and 200", stream, statusCode)
	}
	if promptTokens != 10 || completionTokens != 5 || totalTokens != 15 {
		t.Errorf("usage = %d/%d/%d, want 10/5/15",
			promptTokens, completionTokens, totalTokens)
	}

	if snapshot := harness.metrics.Snapshot(); snapshot.SSECompletedTotal != 1 ||
		snapshot.ActiveSSEStreams != 0 {
		t.Errorf("sse metrics = %d completed / %d active, want 1 and 0",
			snapshot.SSECompletedTotal, snapshot.ActiveSSEStreams)
	}
}

func TestAnAbandonedStreamIsLoggedAsAClientDisconnect(t *testing.T) {
	released := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		w.Write([]byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
		// 这个流始终没有终止事件，客户端先放弃了。
		<-released
	}))
	defer server.Close()
	defer close(released)

	harness := newProxyHarness(t)
	upstream := models.UpstreamRow{
		ID: 1, Name: "channel", BaseURL: server.URL,
		ExtraHeaders: "{}", AutoWeightEnabled: 1, Enabled: 1, Weight: 100,
	}
	harness.registerUpstream(t, &upstream)

	requestCtx := testRequestContext()
	prepared, err := PrepareRequest(http.Header{}, &upstream, requestCtx.Method,
		requestCtx.Path, "", nil, []byte(`{"model":"m","stream":true}`),
		requestCtx.LogBodyMaxBytes)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}

	response, err := ProxyRequest(context.Background(), harness.deps, testPolicy(),
		&upstream, requestCtx, prepared)
	if err != nil {
		t.Fatalf("proxy: %v", err)
	}

	// 读完第一个事件，就像客户端那样扔下这个流。
	buffer := make([]byte, 64)
	if _, err := response.Body.Read(buffer); err != nil {
		t.Fatalf("read first event: %v", err)
	}
	response.Body.Close()

	harness.waitForLogs(t, 1)

	var statusCode int64
	var logError sql.NullString
	if err := harness.database.QueryRow(
		"SELECT status_code, error FROM request_logs WHERE id = 1").
		Scan(&statusCode, &logError); err != nil {
		t.Fatalf("read log: %v", err)
	}
	if statusCode != 499 {
		t.Errorf("status = %d, want 499 for an abandoned stream", statusCode)
	}
	if !logError.Valid || logError.String == "" {
		t.Error("an abandoned stream was logged without an explanation")
	}

	if snapshot := harness.metrics.Snapshot(); snapshot.SSEClientDisconnectsTotal != 1 ||
		snapshot.ActiveSSEStreams != 0 {
		t.Errorf("sse metrics = %d disconnects / %d active, want 1 and 0",
			snapshot.SSEClientDisconnectsTotal, snapshot.ActiveSSEStreams)
	}
}

func TestAnUnreachableUpstreamIsReportedAndCharged(t *testing.T) {
	harness := newProxyHarness(t)
	upstream := models.UpstreamRow{
		ID: 1, Name: "channel",
		// 没有程序监听的端口，拨号会立刻失败。
		BaseURL:      "http://127.0.0.1:1",
		ExtraHeaders: "{}", AutoWeightEnabled: 1, Enabled: 1, Weight: 100,
	}
	harness.registerUpstream(t, &upstream)

	requestCtx := testRequestContext()
	prepared, err := PrepareRequest(http.Header{}, &upstream, requestCtx.Method,
		requestCtx.Path, "", nil, []byte(`{"model":"m"}`), requestCtx.LogBodyMaxBytes)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}

	if _, err := ProxyRequest(context.Background(), harness.deps, testPolicy(),
		&upstream, requestCtx, prepared); err == nil {
		t.Fatal("an unreachable upstream did not report an error")
	}

	snapshot := harness.deps.AutoWeight.Snapshot(upstream.ID, upstream.Weight, true, testPolicy())
	if snapshot.Score >= MaxHealthScore {
		t.Errorf("health score = %d, want it reduced by the failure", snapshot.Score)
	}

	harness.waitForLogs(t, 1)
	var statusCode int64
	if err := harness.database.QueryRow(
		"SELECT status_code FROM request_logs WHERE id = 1").Scan(&statusCode); err != nil {
		t.Fatalf("read status: %v", err)
	}
	if statusCode != 502 {
		t.Errorf("status = %d, want 502 for a failed dial", statusCode)
	}
}

func TestAStreamCancelledByTheClientIsNotChargedToTheChannel(t *testing.T) {
	released := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		w.Write([]byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
		// 上游还在工作，先走的是客户端。
		<-released
	}))
	defer server.Close()
	defer close(released)

	harness := newProxyHarness(t)
	upstream := models.UpstreamRow{
		ID: 1, Name: "channel", BaseURL: server.URL,
		ExtraHeaders: "{}", AutoWeightEnabled: 1, Enabled: 1, Weight: 100,
	}
	harness.registerUpstream(t, &upstream)

	requestCtx := testRequestContext()
	prepared, err := PrepareRequest(http.Header{}, &upstream, requestCtx.Method,
		requestCtx.Path, "", nil, []byte(`{"model":"m","stream":true}`),
		requestCtx.LogBodyMaxBytes)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	response, err := ProxyRequest(ctx, harness.deps, testPolicy(), &upstream, requestCtx, prepared)
	if err != nil {
		t.Fatalf("proxy: %v", err)
	}

	buffer := make([]byte, 64)
	if _, err := response.Body.Read(buffer); err != nil {
		t.Fatalf("read first event: %v", err)
	}

	// 在读取等下一个事件时取消：客户端中途离开，实际就表现在这里，是一个和上游
	// 出错分不出来的读错误。
	cancel()
	if _, err := response.Body.Read(buffer); err == nil {
		t.Fatal("the cancelled request did not fail the read")
	}
	response.Body.Close()

	harness.waitForLogs(t, 1)

	var statusCode int64
	if err := harness.database.QueryRow(
		"SELECT status_code FROM request_logs WHERE id = 1").Scan(&statusCode); err != nil {
		t.Fatalf("read log: %v", err)
	}
	if statusCode != 499 {
		t.Errorf("status = %d, want 499 for a client that walked away", statusCode)
	}

	// 渠道没有做错什么。以前这也扣健康分，用户按一下 Esc 这样的日常操作，就能把
	// 健康渠道的权重拖到零。
	health := harness.deps.AutoWeight.Snapshot(upstream.ID, upstream.Weight, true, testPolicy())
	if health.Score != 100 {
		t.Errorf("health score = %d, want 100 after a client cancellation", health.Score)
	}

	snapshot := harness.metrics.Snapshot()
	if snapshot.SSEClientDisconnectsTotal != 1 {
		t.Errorf("client disconnects = %d, want 1", snapshot.SSEClientDisconnectsTotal)
	}
	if snapshot.SSEUpstreamErrorsTotal != 0 {
		t.Errorf("upstream errors = %d, want 0", snapshot.SSEUpstreamErrorsTotal)
	}
}

func TestACompletedStreamIsNotChargedForTheReadThatFollowsIt(t *testing.T) {
	released := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		w.Write([]byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n"))
		w.Write([]byte("data: [DONE]\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
		// 回答已经完整，但连接一直开着，直到这次尝试超时：上游发完终止事件却不
		// 关连接，就是这个样子。
		<-released
	}))
	defer server.Close()
	defer close(released)

	harness := newProxyHarness(t)
	upstream := models.UpstreamRow{
		ID: 1, Name: "channel", BaseURL: server.URL, TimeoutSeconds: 0.3,
		ExtraHeaders: "{}", AutoWeightEnabled: 1, Enabled: 1, Weight: 100,
	}
	harness.registerUpstream(t, &upstream)

	requestCtx := testRequestContext()
	prepared, err := PrepareRequest(http.Header{}, &upstream, requestCtx.Method,
		requestCtx.Path, "", nil, []byte(`{"model":"m","stream":true}`),
		requestCtx.LogBodyMaxBytes)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}

	response, err := ProxyRequest(context.Background(), harness.deps, testPolicy(),
		&upstream, requestCtx, prepared)
	if err != nil {
		t.Fatalf("proxy: %v", err)
	}

	buffer := make([]byte, 256)
	for {
		if _, err := response.Body.Read(buffer); err != nil {
			break
		}
	}
	response.Body.Close()

	harness.waitForLogs(t, 1)

	var statusCode int64
	if err := harness.database.QueryRow(
		"SELECT status_code FROM request_logs WHERE id = 1").Scan(&statusCode); err != nil {
		t.Fatalf("read log: %v", err)
	}
	if statusCode != 200 {
		t.Errorf("status = %d, want 200 for a stream that reached its terminal event", statusCode)
	}

	// 日志记的是成功，健康分也必须一致。以前打分不在同一道保护里，一个流会既算
	// 成功又算失败。
	health := harness.deps.AutoWeight.Snapshot(upstream.ID, upstream.Weight, true, testPolicy())
	if health.Score != 100 {
		t.Errorf("health score = %d, want 100 for a completed stream", health.Score)
	}
}

func TestAChannelThatCannotBuildARequestIsChargedForIt(t *testing.T) {
	harness := newProxyHarness(t)
	// 这个 base URL 存得进库，构造请求时却通不过。这样的渠道，给它什么请求都会
	// 失败，必须扣健康分，否则权重一直是满的，还会接着选它。
	upstream := models.UpstreamRow{
		ID: 1, Name: "channel", BaseURL: "http://example.com/\x7f",
		ExtraHeaders: "{}", AutoWeightEnabled: 1, Enabled: 1, Weight: 100,
	}
	harness.registerUpstream(t, &upstream)

	requestCtx := testRequestContext()
	prepared, err := PrepareRequest(http.Header{}, &upstream, requestCtx.Method,
		requestCtx.Path, "", nil, []byte(`{"model":"m"}`), requestCtx.LogBodyMaxBytes)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}

	if _, err := ProxyRequest(context.Background(), harness.deps, testPolicy(),
		&upstream, requestCtx, prepared); err == nil {
		t.Fatal("expected the request build to fail")
	}

	health := harness.deps.AutoWeight.Snapshot(upstream.ID, upstream.Weight, true, testPolicy())
	if health.Score == 100 {
		t.Error("a channel that cannot build a request kept full health")
	}

	// 它仍然要留下一行日志，失败才看得见。
	harness.waitForLogs(t, 1)
}

func TestABufferedResponseTheClientLeftIsLoggedAsAClientAbort(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"usage":{"prompt_tokens":11,"completion_tokens":7,"total_tokens":18}}`))
	}))
	defer server.Close()

	harness := newProxyHarness(t)
	upstream := models.UpstreamRow{
		ID: 1, Name: "channel", BaseURL: server.URL,
		ExtraHeaders: "{}", AutoWeightEnabled: 1, Enabled: 1, Weight: 100,
	}
	harness.registerUpstream(t, &upstream)

	requestCtx := testRequestContext()
	prepared, err := PrepareRequest(http.Header{}, &upstream, requestCtx.Method,
		requestCtx.Path, "", nil, []byte(`{"model":"m"}`), requestCtx.LogBodyMaxBytes)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	response, err := ProxyRequest(ctx, harness.deps, testPolicy(), &upstream, requestCtx, prepared)
	if err != nil {
		t.Fatalf("proxy: %v", err)
	}

	// 上游已经完整应答，但处理函数还没交付完，客户端就走了。流式路径把这种情况
	// 记为 499；这条路径以前记的是上游的 200，控制台按客户端断开筛选时，就只看
	// 得到恰好走流式的请求。
	cancel()
	response.Body.Close()

	harness.waitForLogs(t, 1)

	var statusCode int64
	var logError sql.NullString
	if err := harness.database.QueryRow(
		"SELECT status_code, error FROM request_logs WHERE id = 1").
		Scan(&statusCode, &logError); err != nil {
		t.Fatalf("read log: %v", err)
	}
	if statusCode != 499 {
		t.Errorf("status = %d, want 499 for a client that left mid-delivery", statusCode)
	}
	if !logError.Valid || logError.String == "" {
		t.Error("the abort was logged without an explanation")
	}
}

func TestABufferedResponseDeliveredInFullKeepsTheUpstreamStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"usage":{"prompt_tokens":11,"completion_tokens":7,"total_tokens":18}}`))
	}))
	defer server.Close()

	harness := newProxyHarness(t)
	upstream := models.UpstreamRow{
		ID: 1, Name: "channel", BaseURL: server.URL,
		ExtraHeaders: "{}", AutoWeightEnabled: 1, Enabled: 1, Weight: 100,
	}
	harness.registerUpstream(t, &upstream)

	requestCtx := testRequestContext()
	prepared, err := PrepareRequest(http.Header{}, &upstream, requestCtx.Method,
		requestCtx.Path, "", nil, []byte(`{"model":"m"}`), requestCtx.LogBodyMaxBytes)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}

	response, err := ProxyRequest(context.Background(), harness.deps, testPolicy(),
		&upstream, requestCtx, prepared)
	if err != nil {
		t.Fatalf("proxy: %v", err)
	}

	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if len(body) == 0 {
		t.Error("the buffered body was empty")
	}
	// 关闭两次：重试先丢弃这个响应，之后处理函数又把它写出，就会这样。
	response.Body.Close()
	response.Body.Close()

	harness.waitForLogs(t, 1)

	var rows int64
	if err := harness.database.QueryRow("SELECT COUNT(*) FROM request_logs").Scan(&rows); err != nil {
		t.Fatalf("count: %v", err)
	}
	if rows != 1 {
		t.Errorf("%d log rows, want exactly one", rows)
	}

	var statusCode int64
	var totalTokens sql.NullInt64
	if err := harness.database.QueryRow(
		"SELECT status_code, total_tokens FROM request_logs WHERE id = 1").
		Scan(&statusCode, &totalTokens); err != nil {
		t.Fatalf("read log: %v", err)
	}
	if statusCode != 200 {
		t.Errorf("status = %d, want the upstream's 200", statusCode)
	}
	if !totalTokens.Valid || totalTokens.Int64 != 18 {
		t.Errorf("total tokens = %v, want the usage to survive the deferral", totalTokens)
	}
}

// proxyOnce 经一个渠道发送一次请求，并把应答读完。
func (h *proxyHarness) proxyOnce(t *testing.T, upstream *models.UpstreamRow, path string) *Response {
	t.Helper()
	requestCtx := testRequestContext()
	requestCtx.Path = path
	prepared, err := PrepareRequest(http.Header{}, upstream, requestCtx.Method,
		requestCtx.Path, "", nil, []byte(`{"model":"m","stream":true}`), requestCtx.LogBodyMaxBytes)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	response, err := ProxyRequest(context.Background(), h.deps, testPolicy(), upstream, requestCtx, prepared)
	if err != nil {
		t.Fatalf("proxy: %v", err)
	}
	io.Copy(io.Discard, response.Body)
	response.Body.Close()
	return response
}

// 408 和 429 以外的 4xx 可能是请求自己的错。以前也扣健康分，几个长到哪个模型都
// 装不下的请求，就能让所有渠道退出路由。
func TestOnlyChannelFaultsAreChargedAtOnce(t *testing.T) {
	harness := newProxyHarness(t)
	for index, tc := range []struct {
		status  int
		charged bool
	}{
		{http.StatusBadRequest, false},
		{http.StatusNotFound, false},
		{http.StatusUnprocessableEntity, false},
		{http.StatusRequestTimeout, true},
		{http.StatusTooManyRequests, true},
		{http.StatusInternalServerError, true},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
		}))
		upstream := models.UpstreamRow{
			ID: int64(index + 1), Name: server.URL, BaseURL: server.URL,
			ExtraHeaders: "{}", AutoWeightEnabled: 1, Enabled: 1, Weight: 100,
		}
		harness.registerUpstream(t, &upstream)
		harness.proxyOnce(t, &upstream, "responses")
		server.Close()

		score := harness.deps.AutoWeight.Snapshot(upstream.ID, upstream.Weight, true, testPolicy()).Score
		if charged := score < MaxHealthScore; charged != tc.charged {
			t.Errorf("status %d: charged=%v, want %v", tc.status, charged, tc.charged)
		}
	}
}

// Anthropic 在 message_start 里报输入，在 message_delta 里报输出；兼容它的上游
// 不一定会在后者里再报一次输入。以前只留最后一次报告，日志和额度都只算了输出。
func TestAnAnthropicStreamCountsTheInputItsStartEventCarried(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.Write([]byte("event: message_start\n" +
			`data: {"type":"message_start","message":{"usage":{"input_tokens":1200,"output_tokens":1}}}` + "\n\n" +
			"event: message_delta\n" +
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":15}}` + "\n\n" +
			"event: message_stop\n" + `data: {"type":"message_stop"}` + "\n\n"))
	}))
	defer server.Close()

	harness := newProxyHarness(t)
	upstream := models.UpstreamRow{
		ID: 1, Name: "anthropic", BaseURL: server.URL,
		ExtraHeaders: "{}", AutoWeightEnabled: 1, Enabled: 1, Weight: 100,
	}
	harness.registerUpstream(t, &upstream)
	harness.proxyOnce(t, &upstream, "messages")
	harness.waitForLogs(t, 1)

	var prompt, completion, total int64
	if err := harness.database.QueryRow(`SELECT prompt_tokens, completion_tokens, total_tokens
        FROM request_logs WHERE id = 1`).Scan(&prompt, &completion, &total); err != nil {
		t.Fatal(err)
	}
	if prompt != 1200 || completion != 15 || total != 1215 {
		t.Errorf("usage = %d/%d/%d, want 1200/15/1215", prompt, completion, total)
	}
}

// 以 200 开始、以错误事件结束的流就是失败。日志按失败记，只有错误怪在渠道头上时
// 才扣它的健康分。
func TestAStreamThatEndsOnAnErrorEventIsLoggedAsAFailure(t *testing.T) {
	harness := newProxyHarness(t)
	for index, tc := range []struct {
		event   string
		charged bool
	}{
		{`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`, true},
		{`{"type":"error","error":{"type":"invalid_request_error","message":"bad"}}`, false},
		{`{"type":"response.failed","response":{"error":{"code":"server_error","message":"x"}}}`, true},
		{`{"error":{"message":"upstream exploded","type":"server_error"}}`, true},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("content-type", "text/event-stream")
			w.Write([]byte("data: " + tc.event + "\n\n"))
		}))
		upstream := models.UpstreamRow{
			ID: int64(index + 1), Name: server.URL, BaseURL: server.URL,
			ExtraHeaders: "{}", AutoWeightEnabled: 1, Enabled: 1, Weight: 100,
		}
		harness.registerUpstream(t, &upstream)
		harness.proxyOnce(t, &upstream, "messages")
		server.Close()

		score := harness.deps.AutoWeight.Snapshot(upstream.ID, upstream.Weight, true, testPolicy()).Score
		if charged := score < MaxHealthScore; charged != tc.charged {
			t.Errorf("%s: charged=%v, want %v", tc.event, charged, tc.charged)
		}
	}
	harness.waitForLogs(t, 4)

	var failures int64
	if err := harness.database.QueryRow(`SELECT COUNT(*) FROM request_logs
        WHERE status_code = 502 AND error LIKE 'upstream reported an error in the stream%'`).
		Scan(&failures); err != nil {
		t.Fatal(err)
	}
	if failures != 4 {
		t.Errorf("%d of 4 streams were logged as failures", failures)
	}
	if snapshot := harness.metrics.Snapshot(); snapshot.SSECompletedTotal != 0 ||
		snapshot.SSEUpstreamErrorsTotal != 4 {
		t.Errorf("sse metrics = %d completed / %d errors, want 0 / 4",
			snapshot.SSECompletedTotal, snapshot.SSEUpstreamErrorsTotal)
	}
}

// 以 text/plain 发来的流仍然是流：用量要从事件里读，不能整段当成一个 JSON 文档
// 来解析，那样会找不到用量。
func TestAStreamWithoutAStreamContentTypeIsStillBilled(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/plain")
		w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n" +
			"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5," +
			"\"total_tokens\":15}}\n\ndata: [DONE]\n\n"))
	}))
	defer server.Close()

	harness := newProxyHarness(t)
	upstream := models.UpstreamRow{
		ID: 1, Name: "channel", BaseURL: server.URL,
		ExtraHeaders: "{}", AutoWeightEnabled: 1, Enabled: 1, Weight: 100,
	}
	harness.registerUpstream(t, &upstream)

	requestCtx := testRequestContext()
	prepared, err := PrepareRequest(http.Header{}, &upstream, requestCtx.Method,
		requestCtx.Path, "", nil, []byte(`{"model":"m","stream":true}`),
		requestCtx.LogBodyMaxBytes)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	response, err := ProxyRequest(context.Background(), harness.deps, testPolicy(),
		&upstream, requestCtx, prepared)
	if err != nil {
		t.Fatalf("proxy: %v", err)
	}
	io.ReadAll(response.Body)
	response.Body.Close()
	harness.waitForLogs(t, 1)

	var stream int64
	var totalTokens sql.NullInt64
	if err := harness.database.QueryRow(`SELECT stream, total_tokens FROM request_logs WHERE id = 1`).
		Scan(&stream, &totalTokens); err != nil {
		t.Fatal(err)
	}
	if stream != 1 || totalTokens.Int64 != 15 {
		t.Errorf("stream=%d total=%v, want a billed stream of 15", stream, totalTokens)
	}
}

// abandonedStream 转发一个上游流，读完第一个数据块，就像客户端离开那样把它关掉，
// 返回日志行。
func abandonedStream(t *testing.T, handler http.HandlerFunc, requestBody string,
	timeoutSeconds float64) (status int64, total sql.NullInt64, prompt sql.NullInt64,
	completion sql.NullInt64, message sql.NullString) {
	t.Helper()
	server := httptest.NewServer(handler)
	defer server.Close()

	harness := newProxyHarness(t)
	upstream := models.UpstreamRow{
		ID: 1, Name: "channel", BaseURL: server.URL, TimeoutSeconds: timeoutSeconds,
		ExtraHeaders: "{}", AutoWeightEnabled: 1, Enabled: 1, Weight: 100,
	}
	harness.registerUpstream(t, &upstream)

	requestCtx := testRequestContext()
	prepared, err := PrepareRequest(http.Header{}, &upstream, requestCtx.Method,
		requestCtx.Path, "", nil, []byte(requestBody), requestCtx.LogBodyMaxBytes)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	clientCtx, leave := context.WithCancel(context.Background())
	response, err := ProxyRequest(clientCtx, harness.deps, testPolicy(), &upstream, requestCtx, prepared)
	if err != nil {
		t.Fatalf("proxy: %v", err)
	}
	if _, err := response.Body.Read(make([]byte, 64<<10)); err != nil {
		t.Fatalf("read first chunk: %v", err)
	}
	leave()
	response.Body.Close()
	harness.waitForLogs(t, 1)

	if err := harness.database.QueryRow(`SELECT status_code, total_tokens, prompt_tokens,
        completion_tokens, error FROM request_logs WHERE id = 1`).
		Scan(&status, &total, &prompt, &completion, &message); err != nil {
		t.Fatal(err)
	}
	return status, total, prompt, completion, message
}

// 用量在最后一段内容之后才到。以前客户端收完内容就走，日志里没有用量，也就从没计费。
func TestAStreamAbandonedBeforeItsUsageIsStillBilled(t *testing.T) {
	status, total, _, _, _ := abandonedStream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\n"))
		w.(http.Flusher).Flush()
		time.Sleep(100 * time.Millisecond)
		w.Write([]byte("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5," +
			"\"total_tokens\":15}}\n\ndata: [DONE]\n\n"))
	}, `{"model":"m","stream":true}`, 0)

	if status != 499 || total.Int64 != 15 {
		t.Errorf("status=%d total=%v, want 499 billed at the reported 15", status, total)
	}
}

// 流结束时还没有用量，就按估算值计费，并在日志里注明。
func TestAStreamAbandonedWithoutUsageIsBilledOnAnEstimate(t *testing.T) {
	status, total, prompt, completion, message := abandonedStream(t,
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("content-type", "text/event-stream")
			w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"a first part\"}}]}\n\n"))
			w.(http.Flusher).Flush()
			time.Sleep(50 * time.Millisecond)
			w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"and more words that follow\"}}]}\n\n"))
		}, `{"model":"m","stream":true,"messages":[{"role":"user","content":"write something long"}]}`, 0)

	if status != 499 || !total.Valid || total.Int64 != prompt.Int64+completion.Int64 ||
		prompt.Int64 == 0 || completion.Int64 < 8 {
		t.Errorf("status=%d prompt=%v completion=%v total=%v, want an estimate", status, prompt,
			completion, total)
	}
	if !strings.Contains(message.String, "usage estimated") {
		t.Errorf("error = %q, want the estimate noted", message.String)
	}
}

// Anthropic 的 message_start 会报输入用量，和一个占位的输出 1。输入照用，输出按
// 已经流出的内容估算。
func TestAnAbandonedMessagesStreamKeepsItsReportedPrompt(t *testing.T) {
	_, total, prompt, completion, _ := abandonedStream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.Write([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":" +
			"{\"usage\":{\"input_tokens\":100,\"output_tokens\":1}}}\n\n"))
		w.(http.Flusher).Flush()
		time.Sleep(50 * time.Millisecond)
		w.Write([]byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\"," +
			"\"delta\":{\"type\":\"text_delta\",\"text\":\"forty characters of streamed answer text\"}}\n\n"))
	}, `{"model":"m","stream":true}`, 0)

	if prompt.Int64 != 100 || completion.Int64 < 10 || total.Int64 != prompt.Int64+completion.Int64 {
		t.Errorf("prompt=%v completion=%v total=%v, want 100 plus the estimated output",
			prompt, completion, total)
	}
}

// 客户端读得慢，不等于上游没了动静：超时只算等待上游的时间。
func TestASlowReaderIsNotAnUpstreamTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		for range 4 {
			w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n"))
			w.(http.Flusher).Flush()
			time.Sleep(20 * time.Millisecond)
		}
		w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer server.Close()

	harness := newProxyHarness(t)
	upstream := models.UpstreamRow{
		ID: 1, Name: "channel", BaseURL: server.URL, TimeoutSeconds: 0.2,
		ExtraHeaders: "{}", AutoWeightEnabled: 1, Enabled: 1, Weight: 100,
	}
	harness.registerUpstream(t, &upstream)
	requestCtx := testRequestContext()
	prepared, err := PrepareRequest(http.Header{}, &upstream, requestCtx.Method,
		requestCtx.Path, "", nil, []byte(`{"model":"m","stream":true}`), requestCtx.LogBodyMaxBytes)
	if err != nil {
		t.Fatal(err)
	}
	response, err := ProxyRequest(context.Background(), harness.deps, testPolicy(), &upstream,
		requestCtx, prepared)
	if err != nil {
		t.Fatal(err)
	}
	buffer := make([]byte, 64)
	for {
		_, err := response.Body.Read(buffer)
		if err != nil {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	response.Body.Close()
	harness.waitForLogs(t, 1)

	var status int64
	if err := harness.database.QueryRow(`SELECT status_code FROM request_logs WHERE id = 1`).
		Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != 200 {
		t.Errorf("status = %d, want 200: the upstream never stalled", status)
	}
}
