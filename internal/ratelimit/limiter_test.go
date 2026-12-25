package ratelimit

import (
	"sync"
	"testing"
	"time"
)

func TestLimiter_NoLimit(t *testing.T) {
	limiter := NewLimiter()
	defer limiter.Close()

	// 没有配置限速，应始终放行
	for range 100 {
		if !limiter.Check(1, nil) {
			t.Fatal("expected request to be allowed when no limits configured")
		}
	}
}

func TestLimiter_RequestsPerMinute(t *testing.T) {
	if testing.Short() {
		t.Skip("waits out a full one-minute window")
	}
	limiter := NewLimiter()
	defer limiter.Close()

	rateLimit := &RateLimit{Requests: 10, Window: time.Minute}
	tokenID := int64(1)

	// 前 10 个请求应放行
	for i := range 10 {
		if !limiter.Check(tokenID, rateLimit) {
			t.Fatalf("request %d should be allowed", i)
		}
	}

	// 第 11 个请求应被限速
	if limiter.Check(tokenID, rateLimit) {
		t.Fatal("expected request to be rate limited")
	}

	// 等窗口滑过去
	time.Sleep(61 * time.Second)

	// 应重新放行
	if !limiter.Check(tokenID, rateLimit) {
		t.Fatal("expected request to be allowed after window expired")
	}
}

func TestLimiter_RequestsPerHour(t *testing.T) {
	limiter := NewLimiter()
	defer limiter.Close()

	rateLimit := &RateLimit{Requests: 5, Window: time.Hour}
	tokenID := int64(2)

	// 前 5 个请求应放行
	for i := range 5 {
		if !limiter.Check(tokenID, rateLimit) {
			t.Fatalf("request %d should be allowed", i)
		}
	}

	// 第 6 个请求应被限速
	if limiter.Check(tokenID, rateLimit) {
		t.Fatal("expected request to be rate limited")
	}
}

func TestLimiter_CustomWindow(t *testing.T) {
	limiter := NewLimiter()
	defer limiter.Close()

	// 每 10 秒 50 个请求
	rateLimit := &RateLimit{Requests: 50, Window: 10 * time.Second}
	tokenID := int64(3)

	// 前 50 个请求应放行
	for i := range 50 {
		if !limiter.Check(tokenID, rateLimit) {
			t.Fatalf("request %d should be allowed", i)
		}
	}

	// 第 51 个请求应被限速
	if limiter.Check(tokenID, rateLimit) {
		t.Fatal("expected request to be rate limited")
	}
}

func TestLimiter_MultipleTokens(t *testing.T) {
	limiter := NewLimiter()
	defer limiter.Close()

	rateLimit := &RateLimit{Requests: 3, Window: time.Minute}

	// 令牌 1 用完自己的额度
	for i := range 3 {
		if !limiter.Check(1, rateLimit) {
			t.Fatalf("token 1 request %d should be allowed", i)
		}
	}
	if limiter.Check(1, rateLimit) {
		t.Fatal("token 1 should be rate limited")
	}

	// 令牌 2 应有自己的额度
	for i := range 3 {
		if !limiter.Check(2, rateLimit) {
			t.Fatalf("token 2 request %d should be allowed", i)
		}
	}
	if limiter.Check(2, rateLimit) {
		t.Fatal("token 2 should be rate limited")
	}
}

func TestLimiter_Concurrent(t *testing.T) {
	limiter := NewLimiter()
	defer limiter.Close()

	rateLimit := &RateLimit{Requests: 100, Window: time.Minute}
	tokenID := int64(4)
	goroutines := 10
	requestsPerGoroutine := 20

	var wg sync.WaitGroup
	allowed := make(chan bool, goroutines*requestsPerGoroutine)

	for range goroutines {
		wg.Go(func() {
			for range requestsPerGoroutine {
				allowed <- limiter.Check(tokenID, rateLimit)
			}
		})
	}

	wg.Wait()
	close(allowed)

	allowedCount := 0
	for result := range allowed {
		if result {
			allowedCount++
		}
	}

	// 前 100 个应放行，其余拦下
	if allowedCount != 100 {
		t.Fatalf("expected 100 allowed requests, got %d", allowedCount)
	}
}

func TestLimiter_SlidingWindow(t *testing.T) {
	limiter := NewLimiter()
	defer limiter.Close()

	// 每 2 秒 3 个请求
	rateLimit := &RateLimit{Requests: 3, Window: 2 * time.Second}
	tokenID := int64(5)

	// 用完 3 次请求
	for i := range 3 {
		if !limiter.Check(tokenID, rateLimit) {
			t.Fatalf("request %d should be allowed", i)
		}
	}

	// 第 4 个请求应被拦下
	if limiter.Check(tokenID, rateLimit) {
		t.Fatal("expected request to be rate limited")
	}

	// 等 1 秒（半个窗口）
	time.Sleep(1 * time.Second)

	// 仍应被拦下（最早的请求还在窗口内）
	if limiter.Check(tokenID, rateLimit) {
		t.Fatal("expected request to be rate limited after 1 second")
	}

	// 桶以整秒为单位，窗口起点也截到整秒，所以桶可能在名义窗口过后还留在范围内，
	// 最多一秒。要等到记下请求的桶离开放宽后的窗口才行。
	time.Sleep(2500 * time.Millisecond)

	// 应重新放行
	if !limiter.Check(tokenID, rateLimit) {
		t.Fatal("expected request to be allowed after window slid")
	}
}

// age 把窗口里记下的桶往过去挪，代替真实流逝的时间，不用等上一天就能测试一天的窗口。
func age(t *testing.T, limiter *Limiter, tokenID int64, by time.Duration) {
	t.Helper()

	limiter.mu.RLock()
	window, ok := limiter.windows[tokenID]
	limiter.mu.RUnlock()
	if !ok {
		t.Fatalf("token %d should be tracked", tokenID)
	}

	window.mu.Lock()
	defer window.mu.Unlock()
	for i := range window.buckets {
		window.buckets[i].second -= int64(by.Seconds())
	}
	window.lastUsed = window.lastUsed.Add(-by)
}

func TestLimiter_CleanupKeepsLongWindowCounts(t *testing.T) {
	limiter := NewLimiter()
	defer limiter.Close()

	// 以前清理会丢掉所有早于固定时长的桶，不管限速实际配置的窗口是多长。一天的
	// 次数每两小时左右就重新发放一遍，放行量是上限的好几倍。
	rateLimit := &RateLimit{Requests: 3, Window: 24 * time.Hour}
	tokenID := int64(11)

	for i := range 3 {
		if !limiter.Check(tokenID, rateLimit) {
			t.Fatalf("request %d should be allowed", i)
		}
	}

	age(t, limiter, tokenID, 3*time.Hour)
	limiter.cleanup()

	if limiter.Check(tokenID, rateLimit) {
		t.Fatal("expected a daily limit to stay exhausted three hours in")
	}
}

func TestLimiter_CleanupReclaimsIdleWindows(t *testing.T) {
	limiter := NewLimiter()
	defer limiter.Close()

	tokenID := int64(12)
	if !limiter.Check(tokenID, &RateLimit{Requests: 5, Window: time.Minute}) {
		t.Fatal("first request should be allowed")
	}

	age(t, limiter, tokenID, 2*time.Hour)
	limiter.cleanup()

	limiter.mu.RLock()
	_, tracked := limiter.windows[tokenID]
	limiter.mu.RUnlock()
	if tracked {
		t.Fatal("expected an idle window to be reclaimed rather than tracked for the life of the process")
	}
}

func TestLimiter_CleanupKeepsWindowInUse(t *testing.T) {
	limiter := NewLimiter()
	defer limiter.Close()

	rateLimit := &RateLimit{Requests: 2, Window: time.Hour}
	tokenID := int64(13)

	for i := range 2 {
		if !limiter.Check(tokenID, rateLimit) {
			t.Fatalf("request %d should be allowed", i)
		}
	}

	// 什么都没过期，清理不能动这些计数。
	limiter.cleanup()

	if limiter.Check(tokenID, rateLimit) {
		t.Fatal("expected the limit to remain exhausted across a cleanup pass")
	}
}

func TestLimiter_ExpiryReleasesBuckets(t *testing.T) {
	limiter := NewLimiter()
	defer limiter.Close()

	rateLimit := &RateLimit{Requests: 100, Window: 2 * time.Second}
	tokenID := int64(14)

	for range 50 {
		if !limiter.Check(tokenID, rateLimit) {
			t.Fatal("request should be allowed")
		}
	}

	// 离开窗口的桶必须释放，不能只要令牌还在发请求，就一直积下去。
	age(t, limiter, tokenID, time.Hour)
	if !limiter.Check(tokenID, rateLimit) {
		t.Fatal("expected a request after the window slid to be allowed")
	}

	limiter.mu.RLock()
	window := limiter.windows[tokenID]
	limiter.mu.RUnlock()

	window.mu.Lock()
	live := len(window.buckets) - window.head
	total := window.total
	window.mu.Unlock()

	if live != 1 {
		t.Fatalf("expected 1 live bucket after expiry, got %d", live)
	}
	if total != 1 {
		t.Fatalf("expected the running total to track the live buckets, got %d", total)
	}
}
