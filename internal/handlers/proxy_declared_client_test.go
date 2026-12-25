package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/liguangsheng/wildtoken/internal/db"
)

// headerUpstream 对所有请求都回同一个状态码，并留存每个请求到达时的请求头。
func headerUpstream(t *testing.T, status int) (*httptest.Server, func() []http.Header) {
	t.Helper()
	var mu sync.Mutex
	var seen []http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Clone())
		mu.Unlock()
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(status)
		if status >= 300 {
			w.Write([]byte(`{"error":{"message":"rejected"}}`))
			return
		}
		w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(server.Close)
	return server, func() []http.Header {
		mu.Lock()
		defer mu.Unlock()
		return seen
	}
}

// sendDeclared 按 evo 的方式发请求：user-agent 用 pi 的，自己的名字放在
// X-Real-Client。
func sendDeclared(router http.Handler, token, model string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"`+model+`"}`))
	request.Header.Set("authorization", "Bearer "+token)
	request.Header.Set("user-agent", "pi/1.9.0")
	request.Header.Set("x-real-client", "evo")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	return recorder
}

// 每条会写日志行的路径都带上这个声明：故障切换换掉的尝试、应答了的尝试，以及
// 无法路由时守卫写下的拒绝。哪个上游都不会收到它。
func TestADeclaredClientIsLoggedOnEveryRowAndNeverForwarded(t *testing.T) {
	state := proxyRateLimitState(t)
	insertCallerToken(t, state.DB, "caller-token")
	rejecting, rejectingSaw := headerUpstream(t, http.StatusBadRequest)
	serving, servingSaw := headerUpstream(t, http.StatusOK)
	createChannel(t, state, "rejecting", rejecting.URL, 999, nil)
	createChannel(t, state, "serving", serving.URL, 100, nil)
	router := proxyRateLimitRouter(state)

	if code := sendDeclared(router, "caller-token", "test-model").Code; code != http.StatusOK {
		t.Fatalf("status %d, want the serving channel's 200", code)
	}
	if code := sendDeclared(router, "caller-token", "unrouted-model").Code; code != http.StatusServiceUnavailable {
		t.Fatalf("status %d for a model nothing serves, want 503", code)
	}

	for name, seen := range map[string][]http.Header{"rejecting": rejectingSaw(), "serving": servingSaw()} {
		if len(seen) != 1 {
			t.Fatalf("%s was called %d times, want once", name, len(seen))
		}
		if got := seen[0].Get("x-real-client"); got != "" {
			t.Errorf("%s received the declared client %q", name, got)
		}
		if got := seen[0].Get("user-agent"); got != "pi/1.9.0" {
			t.Errorf("%s received user-agent %q, want the caller's", name, got)
		}
	}

	state.LogWriter.Close()
	logs, err := db.ListLogs(context.Background(), state.DB, 10, 0, nil, db.LogFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 3 {
		t.Fatalf("logged %d rows, want the retried attempt, the answer and the refusal", len(logs))
	}
	for _, entry := range logs {
		if entry.DeclaredClient == nil || *entry.DeclaredClient != "evo" || entry.ClientType != "pi" {
			t.Errorf("row %d: declared %v, client type %q; want evo and pi",
				entry.ID, entry.DeclaredClient, entry.ClientType)
		}
	}

	detail, found, err := db.GetLogDetail(context.Background(), state.DB, logs[0].ID)
	if err != nil || !found {
		t.Fatalf("detail: found=%v err=%v", found, err)
	}
	if detail.DeclaredClient == nil || *detail.DeclaredClient != "evo" {
		t.Errorf("detail declared client = %v, want evo", detail.DeclaredClient)
	}
}

// 调用方没有报客户端名时存 NULL，控制台能把它和有名字的区分开。
func TestAnUndeclaredClientIsStoredAsNull(t *testing.T) {
	state := proxyRateLimitState(t)
	insertCallerToken(t, state.DB, "caller-token")
	serving, _ := headerUpstream(t, http.StatusOK)
	createChannel(t, state, "serving", serving.URL, 100, nil)

	if code := sendProxyRequest(proxyRateLimitRouter(state), "caller-token").Code; code != http.StatusOK {
		t.Fatalf("status %d, want 200", code)
	}

	state.LogWriter.Close()
	logs, err := db.ListLogs(context.Background(), state.DB, 10, 0, nil, db.LogFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 1 || logs[0].DeclaredClient != nil {
		t.Fatalf("logged %+v, want one row without a declared client", logs)
	}
}
