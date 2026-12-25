package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/liguangsheng/wildtoken/internal/appstate"
	"github.com/liguangsheng/wildtoken/internal/db"
	"github.com/liguangsheng/wildtoken/internal/models"
)

// loggedAttempt 是 request_logs 的一行，只取这些尝试测试要看的列。
type loggedAttempt struct {
	id        int64
	upstream  string
	status    int
	requestID sql.NullInt64
	retried   bool
}

// loggedAttempts 让日志写入器落盘，再读出全部行，旧的在前。
func loggedAttempts(t *testing.T, state *appstate.State) []loggedAttempt {
	t.Helper()
	state.LogWriter.Close()
	rows, err := state.DB.Query(`SELECT id, COALESCE(upstream_name, ''), COALESCE(status_code, 0),
        request_id, retried FROM request_logs ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	var logged []loggedAttempt
	for rows.Next() {
		var row loggedAttempt
		if err := rows.Scan(&row.id, &row.upstream, &row.status, &row.requestID, &row.retried); err != nil {
			t.Fatal(err)
		}
		logged = append(logged, row)
	}
	return logged
}

// shape 把各行写成 "name:status:retried" 的形式，用于比较。
func shape(logged []loggedAttempt) []string {
	out := make([]string, len(logged))
	for i, row := range logged {
		mark := "final"
		if row.retried {
			mark = "retried"
		}
		out[i] = row.upstream + ":" + http.StatusText(row.status) + ":" + mark
	}
	return out
}

// oneRequest 检查这些行的请求 id 都有值，而且相同。
func oneRequest(t *testing.T, logged []loggedAttempt) {
	t.Helper()
	for _, row := range logged {
		if !row.requestID.Valid || row.requestID != logged[0].requestID {
			t.Fatalf("rows %+v do not share one request id", logged)
		}
	}
}

func usageRequests(t *testing.T, state *appstate.State) (requests, errors int64) {
	t.Helper()
	if err := state.DB.QueryRow(`SELECT COALESCE(SUM(requests), 0), COALESCE(SUM(errors), 0)
        FROM usage_hourly`).Scan(&requests, &errors); err != nil {
		t.Fatal(err)
	}
	return requests, errors
}

// 故障切换换掉的那次尝试也要进日志，标为 retried，这样请求只计一次，而且不算失败。
func TestAFailoverLogsTheReplacedAttemptAsRetried(t *testing.T) {
	state := proxyRateLimitState(t)
	insertCallerToken(t, state.DB, "caller-token")
	rejecting, _ := statusUpstream(t, http.StatusBadRequest)
	serving, _ := countingUpstream(t)
	createChannel(t, state, "rejecting", rejecting.URL, 999, nil)
	createChannel(t, state, "serving", serving.URL, 100, nil)

	if code := sendProxyRequest(proxyRateLimitRouter(state), "caller-token").Code; code != http.StatusOK {
		t.Fatalf("status %d, want the serving channel's 200", code)
	}

	logged := loggedAttempts(t, state)
	want := []string{"rejecting:Bad Request:retried", "serving:OK:final"}
	if got := shape(logged); !slices.Equal(got, want) {
		t.Fatalf("logged %v, want %v", got, want)
	}
	oneRequest(t, logged)
	if requests, errors := usageRequests(t, state); requests != 1 || errors != 0 {
		t.Errorf("usage counted %d requests, %d errors; want 1 and 0", requests, errors)
	}

	detail, found, err := db.GetLogDetail(context.Background(), state.DB, logged[1].id)
	if err != nil || !found {
		t.Fatalf("detail: found=%v err=%v", found, err)
	}
	if len(detail.Attempts) != 2 || !detail.Attempts[0].Retried || detail.Attempts[1].Retried {
		t.Errorf("detail lists attempts %+v, want the retried one, then this one", detail.Attempts)
	}

	// 接口输出的 JSON 也要带上这条链：以前手写的序列化漏了它。
	response := adminCall(t, http.MethodGet, "/api/admin/logs/{id}",
		"/api/admin/logs/"+strconv.FormatInt(logged[1].id, 10), AdminGetLogDetail(state), "")
	var served struct {
		ID       int64                  `json:"id"`
		Attempts []models.RequestLogOut `json:"attempts"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &served); err != nil {
		t.Fatalf("detail: %d %s", response.Code, response.Body.String())
	}
	if served.ID != logged[1].id || len(served.Attempts) != 2 || served.Attempts[0].ID != logged[0].id {
		t.Errorf("the detail endpoint served id %d with attempts %+v, want both rows",
			served.ID, served.Attempts)
	}

	// 控制台读到的是同一条尝试链，不带载荷。
	router := chi.NewRouter()
	router.Get("/api/admin/logs/{id}/attempts", AdminListLogAttempts(state))
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet,
		"/api/admin/logs/"+strconv.FormatInt(logged[0].id, 10)+"/attempts", nil))
	var page struct {
		Items []models.RequestLogOut `json:"items"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &page); err != nil {
		t.Fatalf("attempts: %d %s", recorder.Code, recorder.Body.String())
	}
	if len(page.Items) != 2 || page.Items[0].ID != logged[0].id || page.Items[1].ID != logged[1].id {
		t.Errorf("attempts endpoint listed %+v, want both rows in order", page.Items)
	}
}

// 所有尝试都失败时，请求以最后一次尝试的结果告终。
func TestARequestFailingEverywhereEndsOnItsLastAttempt(t *testing.T) {
	state := proxyRateLimitState(t)
	insertCallerToken(t, state.DB, "caller-token")
	rejecting, _ := statusUpstream(t, http.StatusBadRequest)
	broken, _ := statusUpstream(t, http.StatusBadGateway)
	createChannel(t, state, "rejecting", rejecting.URL, 999, nil)
	createChannel(t, state, "broken", broken.URL, 100, nil)

	if code := sendProxyRequest(proxyRateLimitRouter(state), "caller-token").Code; code != http.StatusBadGateway {
		t.Fatalf("status %d, want the last channel's 502", code)
	}

	logged := loggedAttempts(t, state)
	want := []string{"rejecting:Bad Request:retried", "broken:Bad Gateway:final"}
	if got := shape(logged); !slices.Equal(got, want) {
		t.Fatalf("logged %v, want %v", got, want)
	}
	oneRequest(t, logged)
	if requests, errors := usageRequests(t, state); requests != 1 || errors != 1 {
		t.Errorf("usage counted %d requests, %d errors; want 1 and 1", requests, errors)
	}
}

// 没有得到应答的尝试先不写，等下一次尝试开始，再记为 retried；最后一次记为
// 请求的结果。
func TestUnansweredAttemptsAreWrittenOnceTheirFateIsKnown(t *testing.T) {
	state := proxyRateLimitState(t)
	insertCallerToken(t, state.DB, "caller-token")
	settings := state.Runtime.Get()
	settings.MaxRetries = 2
	settings.SameUpstreamRetryIntervalMs = 0
	state.Runtime.Set(settings)

	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	createChannel(t, state, "gone", gone.URL, 100, nil)

	if code := sendProxyRequest(proxyRateLimitRouter(state), "caller-token").Code; code != http.StatusBadGateway {
		t.Fatalf("status %d, want 502", code)
	}

	logged := loggedAttempts(t, state)
	want := []string{"gone:Bad Gateway:retried", "gone:Bad Gateway:retried", "gone:Bad Gateway:final"}
	if got := shape(logged); !slices.Equal(got, want) {
		t.Fatalf("logged %v, want %v", got, want)
	}
	oneRequest(t, logged)
}

// 存储的请求头已经拼不出请求的渠道，也算一次尝试。没有其他渠道可用时，另用一行
// 记录请求的结果。
func TestMisconfiguredChannelsAreAttempts(t *testing.T) {
	for _, withHealthy := range []bool{true, false} {
		name := "only broken"
		if withHealthy {
			name = "broken then healthy"
		}
		t.Run(name, func(t *testing.T) {
			state := proxyRateLimitState(t)
			insertCallerToken(t, state.DB, "caller-token")
			broken, _ := countingUpstream(t)
			createChannel(t, state, "broken", broken.URL, 999, nil)
			if withHealthy {
				healthy, _ := countingUpstream(t)
				createChannel(t, state, "healthy", healthy.URL, 100, nil)
			}
			if _, err := state.DB.Exec(`UPDATE upstreams SET extra_headers = '{"Bad Header":"x"}'
                WHERE name = 'broken'`); err != nil {
				t.Fatal(err)
			}
			state.Routing.Invalidate()

			code := sendProxyRequest(proxyRateLimitRouter(state), "caller-token").Code
			logged := loggedAttempts(t, state)
			want := []string{"broken:Bad Gateway:retried", ":Bad Gateway:final"}
			wantCode := http.StatusBadGateway
			if withHealthy {
				want = []string{"broken:Bad Gateway:retried", "healthy:OK:final"}
				wantCode = http.StatusOK
			}
			if code != wantCode {
				t.Fatalf("status %d, want %d", code, wantCode)
			}
			if got := shape(logged); !slices.Equal(got, want) {
				t.Fatalf("logged %v, want %v", got, want)
			}
			oneRequest(t, logged)
		})
	}
}

// sseChannel 流式发送 parts，每发一段就 flush。
func sseChannel(t *testing.T, parts ...string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		for _, part := range parts {
			w.Write([]byte(part))
			w.(http.Flusher).Flush()
		}
	}))
	t.Cleanup(server.Close)
	return server
}

const (
	streamStart  = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":5}}}\n\n"
	streamText   = "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"answer\"}}\n\n"
	streamStop   = "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	streamFailed = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"gateway_concurrency_limit\",\"message\":\"Concurrency limit exceeded\"}}\n\n"
)

const streamRequest = `{"model":"test-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`

// streamThroughServer 通过真实连接发送流式请求，流扣住期间发出的响应头、ping 和
// flush 就和线上一样经过 net/http。
func streamThroughServer(t *testing.T, router http.Handler) (int, string) {
	t.Helper()
	server := httptest.NewServer(router)
	defer server.Close()

	request, _ := http.NewRequest(http.MethodPost, server.URL+"/v1/messages",
		strings.NewReader(streamRequest))
	request.Header.Set("authorization", "Bearer caller-token")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(body)
}

// 还没出内容就失败的流转给下一个渠道，客户端只会收到后者的应答。
func TestAStreamFailingBeforeContentMovesToTheNextChannel(t *testing.T) {
	state := proxyRateLimitState(t)
	insertCallerToken(t, state.DB, "caller-token")
	createChannel(t, state, "busy", sseChannel(t, streamStart, streamFailed).URL, 999, nil)
	createChannel(t, state, "free", sseChannel(t, streamStart, streamText, streamStop).URL, 100, nil)

	code, body := streamThroughServer(t, proxyRateLimitRouter(state))
	if code != http.StatusOK || !strings.HasSuffix(body, streamStart+streamText+streamStop) {
		t.Fatalf("status %d body %q, want the free channel's stream", code, body)
	}
	if strings.Contains(body, "Concurrency") {
		t.Errorf("the client saw the busy channel's error: %q", body)
	}

	logged := loggedAttempts(t, state)
	want := []string{"busy:Bad Gateway:retried", "free:OK:final"}
	if got := shape(logged); !slices.Equal(got, want) {
		t.Fatalf("logged %v, want %v", got, want)
	}
	oneRequest(t, logged)
	if requests, errors := usageRequests(t, state); requests != 1 || errors != 0 {
		t.Errorf("usage counted %d requests, %d errors; want 1 and 0", requests, errors)
	}
}

// 客户端已经拿到第一个流的响应头。下一个渠道回的不是流时，就把第一个流原样发给
// 客户端。
func TestAFailedStreamIsReplayedWhenNothingElseCanFollowIt(t *testing.T) {
	state := proxyRateLimitState(t)
	insertCallerToken(t, state.DB, "caller-token")
	limited, _ := statusUpstream(t, http.StatusTooManyRequests)
	createChannel(t, state, "busy", sseChannel(t, streamStart, streamFailed).URL, 999, nil)
	createChannel(t, state, "limited", limited.URL, 100, nil)

	code, body := streamThroughServer(t, proxyRateLimitRouter(state))
	if code != http.StatusOK || !strings.HasSuffix(body, streamStart+streamFailed) {
		t.Fatalf("status %d body %q, want the busy channel's stream as sent", code, body)
	}

	// 重放的流交付完才写日志，所以排在后来那次尝试的后面。
	logged := loggedAttempts(t, state)
	want := []string{"limited:Too Many Requests:retried", "busy:Bad Gateway:final"}
	if got := shape(logged); !slices.Equal(got, want) {
		t.Fatalf("logged %v, want %v", got, want)
	}
	oneRequest(t, logged)
}

// 有的中转发过保活注释之后才出错，把错误直接写成裸正文。没有渠道能应答时，
// 客户端要以它读得懂的事件形式收到这个错误。
func TestABareErrorReachesTheClientAsAnEvent(t *testing.T) {
	state := proxyRateLimitState(t)
	insertCallerToken(t, state.DB, "caller-token")
	relay := sseChannel(t, ": PING\n\n",
		`{"type":"error","error":{"type":"new_api_error","message":"no answer"}}`)
	createChannel(t, state, "first", relay.URL, 999, nil)
	createChannel(t, state, "second", relay.URL, 100, nil)

	code, body := streamThroughServer(t, proxyRateLimitRouter(state))
	event := "event: error\ndata: " +
		`{"error":{"code":"new_api_error","message":"the upstream request failed: no answer",` +
		`"type":"api_error"},"type":"error"}` + "\n\n"
	if code != http.StatusOK || !strings.HasSuffix(body, ": PING\n\n"+event) {
		t.Fatalf("status %d body %q, want the error as an event", code, body)
	}
	if strings.Count(body, "no answer") != 1 {
		t.Errorf("the client saw both channels' errors: %q", body)
	}

	logged := loggedAttempts(t, state)
	want := []string{"first:Bad Gateway:retried", "second:Bad Gateway:final"}
	if got := shape(logged); !slices.Equal(got, want) {
		t.Fatalf("logged %v, want %v", got, want)
	}
	oneRequest(t, logged)
}
