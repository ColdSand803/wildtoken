package handlers

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/liguangsheng/wildtoken/internal/appstate"
	"github.com/liguangsheng/wildtoken/internal/db"
	"github.com/liguangsheng/wildtoken/internal/middleware"
	"github.com/liguangsheng/wildtoken/internal/models"
)

// noRetries 让失败的请求只尝试一次，测试就不必等完同一渠道的重试间隔。
func noRetries(state *appstate.State) {
	settings := state.Runtime.Get()
	settings.MaxRetries = 0
	state.Runtime.Set(settings)
}

func proxyCall(router http.Handler, method, path, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("authorization", "Bearer caller-token")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	return recorder
}

// 文件、批处理之类属于所有令牌共用的上游账户，网关不转发。
func TestAnAccountEndpointIsNotRelayed(t *testing.T) {
	state := proxyRateLimitState(t)
	server, hits := countingUpstream(t)
	insertCallerToken(t, state.DB, "caller-token")
	createChannel(t, state, "only", server.URL, 100, nil)

	response := proxyCall(proxyRateLimitRouter(state), http.MethodGet, "/v1/files", "")
	if response.Code != http.StatusNotFound || hits.Load() != 0 {
		t.Errorf("status=%d hits=%d, want 404 without reaching the upstream",
			response.Code, hits.Load())
	}
}

// 超限的正文以 413 拒绝，错误按调用方所用的协议返回。
func TestAnOversizedBodyIsRefusedInTheCallersProtocol(t *testing.T) {
	state := proxyRateLimitState(t)
	insertCallerToken(t, state.DB, "caller-token")

	oversized := io.MultiReader(strings.NewReader(`{"model":"m","x":"`),
		io.LimitReader(zeros{}, maxDownstreamBodyBytes))
	request := httptest.NewRequest(http.MethodPost, "/v1/messages", oversized)
	request.Header.Set("x-api-key", "caller-token")
	recorder := httptest.NewRecorder()
	proxyRateLimitRouter(state).ServeHTTP(recorder, request)

	if recorder.Code != http.StatusRequestEntityTooLarge ||
		!strings.Contains(recorder.Body.String(), `"type":"error"`) {
		t.Errorf("returned %d %s, want an Anthropic-shaped 413", recorder.Code, recorder.Body.String())
	}
}

// 声明的长度超限时，读取之前就拒绝；边收边才发现超限的情况，见上一个用例。
func TestADeclaredOversizedBodyIsRefusedUnread(t *testing.T) {
	state := proxyRateLimitState(t)
	insertCallerToken(t, state.DB, "caller-token")

	body := &countingReader{}
	request := httptest.NewRequest(http.MethodPost, "/v1/messages", body)
	request.ContentLength = maxDownstreamBodyBytes + 1
	request.Header.Set("x-api-key", "caller-token")
	recorder := httptest.NewRecorder()
	proxyRateLimitRouter(state).ServeHTTP(recorder, request)

	if recorder.Code != http.StatusRequestEntityTooLarge || body.read != 0 {
		t.Errorf("returned %d after reading %d bytes, want 413 unread", recorder.Code, body.read)
	}
}

// 声明了长度的正文要完整读入，而且只按这个大小分配一次内存。
func TestADeclaredBodyIsReadWhole(t *testing.T) {
	sent := `{"model":"m","messages":[{"role":"user","content":"` + strings.Repeat("é", 70000) + `"}]}`
	request := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(sent))
	body, err := readDownstreamBody(httptest.NewRecorder(), request)
	if err != nil || string(body) != sent || cap(body) != len(sent) {
		t.Fatalf("read %d bytes (cap %d), err %v; want %d exactly", len(body), cap(body), err, len(sent))
	}

	short := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(sent[:10]))
	short.ContentLength = int64(len(sent))
	if _, err := readDownstreamBody(httptest.NewRecorder(), short); err == nil {
		t.Fatal("a body shorter than its declared length was accepted")
	}
}

type countingReader struct{ read int }

func (c *countingReader) Read(p []byte) (int, error) {
	c.read += len(p)
	for i := range p {
		p[i] = '0'
	}
	return len(p), nil
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = '0'
	}
	return len(p), nil
}

// 传输层的错误里带着上游的 URL、路径和查询参数。这些只能进日志，对调用方只说
// 上游失败。
func TestAFailedUpstreamIsNotDescribedToTheCaller(t *testing.T) {
	state := proxyRateLimitState(t)
	noRetries(state)
	insertCallerToken(t, state.DB, "caller-token")
	createChannel(t, state, "unreachable", "http://127.0.0.1:1/tenant-secret", 100, nil)

	response := sendProxyRequest(proxyRateLimitRouter(state), "caller-token")
	if response.Code != http.StatusBadGateway || strings.Contains(response.Body.String(), "tenant-secret") ||
		strings.Contains(response.Body.String(), "127.0.0.1") {
		t.Errorf("returned %d %s, want a 502 that names no upstream", response.Code, response.Body.String())
	}
}

// 超时回 504，和日志里记的一致，不是 502。
func TestAnUpstreamTimeoutAnswers504(t *testing.T) {
	state := proxyRateLimitState(t)
	noRetries(state)
	insertCallerToken(t, state.DB, "caller-token")
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer server.Close()
	defer close(release)

	timeout := 0.1
	input := models.DefaultUpstreamIn()
	input.Name = "slow"
	input.BaseURL = server.URL
	input.ModelNames = []string{"test-model"}
	input.TimeoutSeconds = &timeout
	if _, err := db.CreateUpstream(context.Background(), state.DB, &input); err != nil {
		t.Fatal(err)
	}

	response := sendProxyRequest(proxyRateLimitRouter(state), "caller-token")
	if response.Code != http.StatusGatewayTimeout {
		t.Errorf("returned %d %s, want 504", response.Code, response.Body.String())
	}
}

// 存储的请求头已经拼不出请求的渠道，记下日志后跳过，请求不能就此结束。
func TestAMisconfiguredChannelIsPassedOver(t *testing.T) {
	state := proxyRateLimitState(t)
	insertCallerToken(t, state.DB, "caller-token")
	broken, brokenHits := countingUpstream(t)
	healthy, healthyHits := countingUpstream(t)
	createChannel(t, state, "broken", broken.URL, 999, nil)
	createChannel(t, state, "healthy", healthy.URL, 100, nil)
	if _, err := state.DB.Exec(`UPDATE upstreams SET extra_headers = '{"Bad Header":"x"}'
        WHERE name = 'broken'`); err != nil {
		t.Fatal(err)
	}
	state.Routing.Invalidate()

	response := sendProxyRequest(proxyRateLimitRouter(state), "caller-token")
	if response.Code != http.StatusOK || healthyHits.Load() != 1 || brokenHits.Load() != 0 {
		t.Fatalf("status=%d healthy=%d broken=%d, want the healthy channel to answer",
			response.Code, healthyHits.Load(), brokenHits.Load())
	}

	state.LogWriter.Close()
	var failed int
	if err := state.DB.QueryRow(`SELECT COUNT(*) FROM request_logs
        WHERE upstream_name = 'broken' AND status_code = 502`).Scan(&failed); err != nil {
		t.Fatal(err)
	}
	if failed != 1 {
		t.Errorf("%d rows record the broken channel's failure, want 1", failed)
	}
}

// 归档的渠道不参与路由，所以单独查它的模型列表时一个都不列，不管旧行的 enabled
// 列写着什么。
func TestAnArchivedChannelListsNoModels(t *testing.T) {
	state := proxyRateLimitState(t)
	insertCallerToken(t, state.DB, "caller-token")
	createChannel(t, state, "parked", "https://example.test", 100, nil)
	if _, err := state.DB.Exec(`UPDATE upstreams SET archived = 1, enabled = 1
        WHERE name = 'parked'`); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := state.DB.QueryRow(`SELECT id FROM upstreams WHERE name = 'parked'`).Scan(&id); err != nil {
		t.Fatal(err)
	}

	router := chi.NewRouter()
	router.Use(middleware.RequireDownstream(state.DB, state.TokenRateLimiter, state.Quotas))
	router.Get("/v1/models", ListModelsHandler(state))
	response := proxyCall(router, http.MethodGet, "/v1/models?upstream="+id, "")
	if strings.Contains(response.Body.String(), "test-model") {
		t.Errorf("an archived channel's models were listed: %s", response.Body.String())
	}
}
