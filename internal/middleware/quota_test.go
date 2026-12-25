package middleware

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/liguangsheng/wildtoken/internal/db"
	"github.com/liguangsheng/wildtoken/internal/models"
	"github.com/liguangsheng/wildtoken/internal/quota"
	"github.com/liguangsheng/wildtoken/internal/ratelimit"
)

func TestAnExhaustedQuotaIsRefusedBeforeReachingAnUpstream(t *testing.T) {
	database := authTestDB(t)
	ctx := context.Background()

	created, err := db.CreateToken(ctx, database, &models.APITokenIn{
		Name: "limited", Enabled: true, LimitExpression: "1M",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	plaintext := created.Token

	// 差一点到上限：请求仍然放行。
	if _, err := database.Exec(
		"UPDATE api_tokens SET used_tokens = 999999 WHERE id = ?", created.ID); err != nil {
		t.Fatalf("seed usage: %v", err)
	}
	if status, _ := probeDownstream(t, database, plaintext); status != http.StatusOK {
		t.Errorf("a token below its limit got %d, want 200", status)
	}

	// 正好到上限：拒绝。跨过上限的那个请求已经让它跑完了，所以边界是
	// "used >= limit"。
	if _, err := database.Exec(
		"UPDATE api_tokens SET used_tokens = 1000000 WHERE id = ?", created.ID); err != nil {
		t.Fatalf("seed usage: %v", err)
	}
	status, body := probeDownstream(t, database, plaintext)
	if status != http.StatusTooManyRequests {
		t.Fatalf("an exhausted token got %d, want 429", status)
	}

	// 额度拒绝不能看着像凭证错误：读到 invalid_api_key 的客户端理应停下来，等人
	// 换 Key；额度用完则靠调高上限或重置用量解决。
	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	errorObject, _ := decoded["error"].(map[string]any)
	message, _ := errorObject["message"].(string)
	if message == "" || message == "Incorrect API key provided" {
		t.Errorf("refusal message = %q, want it to name the quota", message)
	}
	if errorType, _ := errorObject["type"].(string); errorType != "insufficient_quota" {
		t.Errorf("error type = %q, want insufficient_quota", errorType)
	}
}

func TestAQuotaRefusalCarriesBothATopLevelCodeAndTheVendorShape(t *testing.T) {
	database := authTestDB(t)
	ctx := context.Background()

	created, err := db.CreateToken(ctx, database, &models.APITokenIn{
		Name: "limited", Enabled: true, LimitExpression: "1K",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := database.Exec(
		"UPDATE api_tokens SET used_tokens = 1000 WHERE id = ?", created.ID); err != nil {
		t.Fatalf("seed usage: %v", err)
	}

	for _, route := range []struct {
		name, path, wantNestedType string
	}{
		{"openai", "/v1/chat/completions", "insufficient_quota"},
		{"anthropic", "/v1/messages", "rate_limit_error"},
	} {
		t.Run(route.name, func(t *testing.T) {
			limiter := ratelimit.NewLimiter()
			handler := RequireDownstream(database, limiter, quota.NewTracker())(http.HandlerFunc(
				func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
			request := httptest.NewRequest(http.MethodPost, route.path, nil)
			request.Header.Set("authorization", "Bearer "+created.Token)
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)

			if recorder.Code != http.StatusTooManyRequests {
				t.Fatalf("status = %d, want 429", recorder.Code)
			}

			var decoded map[string]any
			if err := json.Unmarshal(recorder.Body.Bytes(), &decoded); err != nil {
				t.Fatalf("decode: %v", err)
			}

			// 针对本网关编写的调用方按顶层分支，不必知道这条路由说的是哪家的协议。
			if decoded["code"] != QuotaExhaustedCode {
				t.Errorf("top-level code = %v, want %s", decoded["code"], QuotaExhaustedCode)
			}
			if decoded["message"] != QuotaExhaustedMessage {
				t.Errorf("top-level message = %v, want %s", decoded["message"], QuotaExhaustedMessage)
			}

			// 厂商 SDK 只看 error 里面，所以那个格式必须保留。
			nested, ok := decoded["error"].(map[string]any)
			if !ok {
				t.Fatalf("error object missing: %s", recorder.Body.String())
			}
			if nested["type"] != route.wantNestedType {
				t.Errorf("nested type = %v, want %s", nested["type"], route.wantNestedType)
			}
			// 具体数字仍在内层的 message 里，和原来一样。
			if message, _ := nested["message"].(string); !strings.Contains(message, "1K") {
				t.Errorf("nested message = %q, want the usage figures", message)
			}
		})
	}
}

func TestAQuotaRefusalIsDistinguishableFromABadKey(t *testing.T) {
	database := authTestDB(t)
	ctx := context.Background()

	created, err := db.CreateToken(ctx, database, &models.APITokenIn{
		Name: "limited", Enabled: true, LimitExpression: "1K",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := database.Exec(
		"UPDATE api_tokens SET used_tokens = 1000 WHERE id = ?", created.ID); err != nil {
		t.Fatalf("seed usage: %v", err)
	}

	// Key 错误仍是 401 invalid_api_key，额度用完是 429 insufficient_quota。两者
	// 混为一谈，客户端就会放弃一个只是没了额度的凭证。
	badStatus, _ := probeDownstream(t, database, "not-a-real-token")
	if badStatus != http.StatusUnauthorized {
		t.Errorf("a wrong key got %d, want 401", badStatus)
	}
	quotaStatus, _ := probeDownstream(t, database, created.Token)
	if quotaStatus != http.StatusTooManyRequests {
		t.Errorf("an exhausted quota got %d, want 429", quotaStatus)
	}
}

func TestAnUnlimitedTokenIsNeverRefusedForQuota(t *testing.T) {
	database := authTestDB(t)
	ctx := context.Background()

	created, err := db.CreateToken(ctx, database, &models.APITokenIn{
		Name: "unlimited", Enabled: true,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// 令牌没有上限时，累计值再大也不能触发限制。
	if _, err := database.Exec(
		"UPDATE api_tokens SET used_tokens = 999999999999 WHERE id = ?", created.ID); err != nil {
		t.Fatalf("seed usage: %v", err)
	}

	if status, _ := probeDownstream(t, database, created.Token); status != http.StatusOK {
		t.Errorf("an unlimited token got %d, want 200", status)
	}
}

func TestTheAdmittedRequestCarriesItsQuotaState(t *testing.T) {
	database := authTestDB(t)
	ctx := context.Background()

	created, err := db.CreateToken(ctx, database, &models.APITokenIn{
		Name: "limited", Enabled: true, LimitExpression: "5M",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := database.Exec(
		"UPDATE api_tokens SET used_tokens = 2000000 WHERE id = ?", created.ID); err != nil {
		t.Fatalf("seed usage: %v", err)
	}

	var seen DownstreamAuth
	limiter := ratelimit.NewLimiter()
	handler := RequireDownstream(database, limiter, quota.NewTracker())(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			seen, _ = DownstreamAuthFrom(r.Context())
		}))

	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	request.Header.Set("authorization", "Bearer "+created.Token)
	handler.ServeHTTP(httptest.NewRecorder(), request)

	if seen.UsedTokens != 2_000_000 {
		t.Errorf("used = %d, want 2000000", seen.UsedTokens)
	}
	if seen.LimitTokens == nil || *seen.LimitTokens != 5_000_000 {
		t.Errorf("limit = %v, want 5000000", seen.LimitTokens)
	}
}

// probeDownstream 让一个请求走一遍中间件，返回调用方会看到的结果。
func probeDownstream(t *testing.T, database *sql.DB, token string) (int, []byte) {
	t.Helper()
	limiter := ratelimit.NewLimiter()
	handler := RequireDownstream(database, limiter, quota.NewTracker())(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))

	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	request.Header.Set("authorization", "Bearer "+token)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder.Code, recorder.Body.Bytes()
}

func TestConcurrentRequestsCannotEachSpendTheLastOfTheQuota(t *testing.T) {
	database := authTestDB(t)
	ctx := context.Background()

	// 额度只够放下几笔暂估用量，容不下同时到来的 64 个调用方。
	limit := 4 * quota.ProvisionalCost
	created, err := db.CreateToken(ctx, database, &models.APITokenIn{
		Name: "limited", Enabled: true,
		LimitExpression: strconv.FormatInt(limit, 10),
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	limiter := ratelimit.NewLimiter()
	defer limiter.Close()

	release := make(chan struct{})
	admitted := make(chan struct{}, 64)
	handler := RequireDownstream(database, limiter, quota.NewTracker())(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			// 把请求停在这里，让所有调用方同时在途：只看库里累计值的检查，
			// 漏掉的就是这个窗口。
			admitted <- struct{}{}
			<-release
			w.WriteHeader(http.StatusOK)
		}))

	var wg sync.WaitGroup
	statuses := make(chan int, 64)
	for range 64 {
		wg.Go(func() {
			request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			request.Header.Set("authorization", "Bearer "+created.Token)
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)
			statuses <- recorder.Code
		})
	}

	// 必须等每个调用方都有了结论，才能放走任何一个；否则先结束的会把额度还回来，
	// 后到的就看到本不属于它们的余量。遭拒的已经报了结果，放行的都停在处理函数里。
	deadline := time.Now().Add(10 * time.Second)
	for len(statuses)+len(admitted) < 64 {
		if time.Now().After(deadline) {
			t.Fatalf("only %d of 64 callers reached a decision",
				len(statuses)+len(admitted))
		}
		time.Sleep(time.Millisecond)
	}

	close(release)
	wg.Wait()
	close(statuses)

	allowed := 0
	for status := range statuses {
		if status == http.StatusOK {
			allowed++
		}
	}
	if allowed != 4 {
		t.Errorf("%d concurrent requests were admitted against a budget for 4", allowed)
	}
}

func TestAdmissionWeighsUsageTheStoredTotalDoesNotShowYet(t *testing.T) {
	database := authTestDB(t)
	ctx := context.Background()

	created, err := db.CreateToken(ctx, database, &models.APITokenIn{
		Name: "limited", Enabled: true, LimitExpression: "1K",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	tracker := quota.NewTracker()
	limiter := ratelimit.NewLimiter()
	defer limiter.Close()

	handler := RequireDownstream(database, limiter, tracker)(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))

	probe := func() int {
		request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		request.Header.Set("authorization", "Bearer "+created.Token)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder.Code
	}

	if status := probe(); status != http.StatusOK {
		t.Fatalf("an unused token got %d, want 200", status)
	}

	// 请求已经结束、日志行还在排队时，额度已经花掉，库里的累计值却仍读作零。
	// 原先只对照累计值放行，同一批 token 就给出去两次。
	tracker.Meter(created.ID, 1000)
	if status := probe(); status != http.StatusTooManyRequests {
		t.Errorf("a token whose usage was still queued got %d, want 429", status)
	}

	// 日志行提交后释放预占，改由库里的累计值体现。
	tracker.Settle(created.ID, 1000)
	if _, err := database.Exec(
		"UPDATE api_tokens SET used_tokens = 1000 WHERE id = ?", created.ID); err != nil {
		t.Fatalf("commit usage: %v", err)
	}
	if status := probe(); status != http.StatusTooManyRequests {
		t.Errorf("an exhausted token got %d, want 429", status)
	}
	if held := tracker.Outstanding(created.ID); held != 0 {
		t.Errorf("tracker still holds %d after the row committed", held)
	}
}
