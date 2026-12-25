package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/liguangsheng/wildtoken/internal/appstate"
	"github.com/liguangsheng/wildtoken/internal/db"
	"github.com/liguangsheng/wildtoken/internal/middleware"
	"github.com/liguangsheng/wildtoken/internal/models"
	"github.com/liguangsheng/wildtoken/internal/proxy"
	"github.com/liguangsheng/wildtoken/internal/ratelimit"
)

// proxyRateLimitState 在共用的处理函数状态上补齐转发请求要用的部件：HTTP
// 客户端、日志写入器和两个限速器。
func proxyRateLimitState(t *testing.T) *appstate.State {
	t.Helper()
	state := upstreamTestState(t)
	state.ActiveRequests = proxy.NewActiveRegistry()
	state.HTTPClient = &http.Client{}
	state.TokenRateLimiter = ratelimit.NewLimiter()
	state.UpstreamRateLimiter = ratelimit.NewLimiter()

	ctx, cancel := context.WithCancel(context.Background())
	state.LogWriter = proxy.NewLogWriter(ctx, state.DB, state.Metrics, 64, state.Quotas)
	t.Cleanup(func() {
		state.LogWriter.Close()
		state.TokenRateLimiter.Close()
		state.UpstreamRateLimiter.Close()
		cancel()
	})
	return state
}

// proxyRateLimitRouter 把 ProxyHandler 接在真正的下游认证后面，请求走的路径和
// 线上流量一样。
func proxyRateLimitRouter(state *appstate.State) http.Handler {
	router := chi.NewRouter()
	router.Use(middleware.RequireDownstream(state.DB, state.TokenRateLimiter, state.Quotas))
	router.Handle("/v1/*", ProxyHandler(state))
	return router
}

func insertCallerToken(t *testing.T, database *sql.DB, value string) {
	t.Helper()
	digest := db.TokenDigest(value)
	if _, err := database.Exec(`INSERT INTO api_tokens
        (name, token, token_hash, token_preview) VALUES ('caller', ?, ?, '…')`,
		digest, digest); err != nil {
		t.Fatalf("insert token: %v", err)
	}
}

func createChannel(t *testing.T, state *appstate.State, name, baseURL string,
	priority int32, rateLimit *string) {
	t.Helper()
	input := models.DefaultUpstreamIn()
	input.Name = name
	input.BaseURL = baseURL
	input.ModelNames = []string{"test-model"}
	input.AutoWeightEnabled = true
	input.Priority = priority
	input.RateLimit = rateLimit
	if _, err := db.CreateUpstream(context.Background(), state.DB, &input); err != nil {
		t.Fatalf("create channel %s: %v", name, err)
	}
}

// countingUpstream 固定回 200，并统计收到几次请求。
func countingUpstream(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("content-type", "application/json")
		w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(server.Close)
	return server, &hits
}

func sendProxyRequest(router http.Handler, token string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"test-model"}`))
	request.Header.Set("authorization", "Bearer "+token)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	return recorder
}

type cancellationTransport struct {
	started chan struct{}
	stopped chan struct{}
}

func (transport cancellationTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	close(transport.started)
	<-request.Context().Done()
	close(transport.stopped)
	return nil, request.Context().Err()
}

func TestAdminCancellationStopsAnInFlightUpstreamRequest(t *testing.T) {
	state := proxyRateLimitState(t)
	transport := cancellationTransport{started: make(chan struct{}), stopped: make(chan struct{})}
	state.HTTPClient = &http.Client{Transport: transport}

	insertCallerToken(t, state.DB, "caller-token")
	createChannel(t, state, "waiting", "https://upstream.test", 100, nil)
	router := proxyRateLimitRouter(state)
	response := make(chan int, 1)
	go func() { response <- sendProxyRequest(router, "caller-token").Code }()

	select {
	case <-transport.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the proxy did not reach the upstream")
	}
	active := state.ActiveRequests.Snapshot().Requests
	if len(active) != 1 || !state.ActiveRequests.Cancel(active[0].ID) {
		t.Fatalf("expected the live proxy request to be cancellable: %+v", active)
	}

	select {
	case <-transport.stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("cancellation did not stop the upstream request")
	}
	select {
	case <-response:
	case <-time.After(5 * time.Second):
		t.Fatal("the proxy handler did not finish after cancellation")
	}
}

func TestARateLimitedChannelFailsOverToTheNextCandidate(t *testing.T) {
	state := proxyRateLimitState(t)
	primary, primaryHits := countingUpstream(t)
	fallback, fallbackHits := countingUpstream(t)

	insertCallerToken(t, state.DB, "caller-token")
	limit := "1/h"
	createChannel(t, state, "primary", primary.URL, 999, &limit)
	createChannel(t, state, "fallback", fallback.URL, 100, nil)
	router := proxyRateLimitRouter(state)

	// 第一个请求走优先级更高的渠道，用掉它窗口里仅有的一次。
	if first := sendProxyRequest(router, "caller-token"); first.Code != http.StatusOK {
		t.Fatalf("first request returned %d: %s", first.Code, first.Body.String())
	}
	if primaryHits.Load() != 1 {
		t.Fatalf("primary hits = %d, want 1", primaryHits.Load())
	}

	// 第二个请求碰上主渠道限速，应当故障切换，而不是回 429。
	if second := sendProxyRequest(router, "caller-token"); second.Code != http.StatusOK {
		t.Fatalf("second request returned %d: %s", second.Code, second.Body.String())
	}
	if fallbackHits.Load() != 1 {
		t.Errorf("fallback hits = %d, want 1", fallbackHits.Load())
	}
	if primaryHits.Load() != 1 {
		t.Errorf("the rate-limited channel was hit again (%d hits)", primaryHits.Load())
	}
}

func TestAllChannelsRateLimitedReturns429(t *testing.T) {
	state := proxyRateLimitState(t)
	server, hits := countingUpstream(t)

	insertCallerToken(t, state.DB, "caller-token")
	limit := "1/h"
	createChannel(t, state, "only", server.URL, 100, &limit)
	router := proxyRateLimitRouter(state)

	if first := sendProxyRequest(router, "caller-token"); first.Code != http.StatusOK {
		t.Fatalf("first request returned %d: %s", first.Code, first.Body.String())
	}

	second := sendProxyRequest(router, "caller-token")
	if second.Code != http.StatusTooManyRequests {
		t.Fatalf("second request returned %d, want 429: %s", second.Code, second.Body.String())
	}
	if hits.Load() != 1 {
		t.Errorf("upstream hits = %d, want the refused request never forwarded", hits.Load())
	}

	// 拒绝响应的顶层是网关自己的错误码，`error` 里是 OpenAI 的限速格式，和令牌
	// 一侧的拒绝相同。
	var body struct {
		Code  string `json:"code"`
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(second.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode refusal: %v", err)
	}
	if body.Code != UpstreamRateLimitedCode {
		t.Errorf("code = %q, want %q", body.Code, UpstreamRateLimitedCode)
	}
	if body.Error.Type != "rate_limit_exceeded" {
		t.Errorf("error.type = %q, want rate_limit_exceeded", body.Error.Type)
	}
}
