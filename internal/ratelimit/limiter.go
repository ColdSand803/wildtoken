// Package ratelimit 用滑动窗口计数器实现限速，令牌和渠道各用一个实例。
package ratelimit

import (
	"sync"
	"time"
)

// Limiter 用滑动窗口计数器限速，窗口以令牌或渠道的 id 为键。
type Limiter struct {
	mu      sync.RWMutex
	windows map[int64]*tokenWindow
	// 清理间隔
	cleanupInterval time.Duration
	done            chan struct{}
	closeOnce       sync.Once
}

// secondBucket 统计一整秒内记下的请求数。
type secondBucket struct {
	second int64
	count  int64
}

// tokenWindow 记录一个令牌或渠道在滑动时间窗口里的请求数。
//
// 时间只往前走，所以桶按升序存放：新请求落在尾部，过期从头部清起，计数的均摊
// 开销是常数，不用每个请求都扫一遍所有桶。
type tokenWindow struct {
	mu      sync.Mutex
	buckets []secondBucket
	// head 是最早一个有效桶的下标。它前面已经清空的部分攒多了一起回收，不是每次
	// 过期都回收。
	head int
	// total 是有效桶的总和，由 expire 和 record 维护，准入时不用再加一遍。
	total int64
	// retain 是最近一次检查所用的窗口，清理以它为准。以前保留的时长是固定的，按
	// 小时、按天的限速都被截成那么长，一天的次数每两小时左右就重新发放一遍。
	//
	// 该按最近的窗口保留，而不是见过的最宽窗口。限速改窄以后，更早的桶再也不会
	// 计入，留着只是浪费内存。
	retain time.Duration
	// lastUsed 是上次检查用到这个窗口的时间。窗口要闲置一段时间才会清理回收，
	// 所以并发的检查刚建好的窗口不会中途被收走。
	lastUsed time.Time
}

// NewLimiter 创建限速器，自动清理过期的窗口。
func NewLimiter() *Limiter {
	limiter := &Limiter{
		windows:         make(map[int64]*tokenWindow),
		cleanupInterval: 5 * time.Minute,
		done:            make(chan struct{}),
	}
	go limiter.cleanupLoop()
	return limiter
}

// Close 停掉后台清理 goroutine。关停的几条路径可能重叠，所以允许多次调用。
func (l *Limiter) Close() {
	l.closeOnce.Do(func() { close(l.done) })
}

// Check 判断请求在配置的限速下能否放行：放行返回 true，超出限速返回 false。
//
// 计数以整秒为单位，窗口起点也截到整秒，所以实际窗口可能比配置的长，最多一秒。
// 误差偏严，限速本该如此：精确窗口会拒绝的请求，这里绝不放行。
func (l *Limiter) Check(tokenID int64, rateLimit *RateLimit) bool {
	if rateLimit == nil {
		return true
	}

	now := time.Now()
	window := l.getOrCreateWindow(tokenID, rateLimit.Window, now)
	window.mu.Lock()
	defer window.mu.Unlock()

	// 每次检查都记下窗口，清理时才能恰好留住这条限速还会计入的历史。
	window.retain = rateLimit.Window
	window.lastUsed = now

	window.expire(now.Add(-rateLimit.Window).Unix())
	if window.total >= rateLimit.Requests {
		return false
	}
	window.record(now.Unix())
	return true
}

// getOrCreateWindow 返回令牌的窗口，没有就新建。
func (l *Limiter) getOrCreateWindow(tokenID int64, retain time.Duration, now time.Time) *tokenWindow {
	l.mu.RLock()
	window, exists := l.windows[tokenID]
	l.mu.RUnlock()

	if exists {
		return window
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	// 拿到写锁后再查一次
	if window, exists = l.windows[tokenID]; exists {
		return window
	}

	window = &tokenWindow{retain: retain, lastUsed: now}
	l.windows[tokenID] = window
	return window
}

// empty 判断是否已经没有可计数的有效桶。
func (w *tokenWindow) empty() bool { return w.head >= len(w.buckets) }

// expire 丢掉已经离开窗口的桶，并同步更新累计值。切片是升序的，扫到第一个有效
// 桶就停。
func (w *tokenWindow) expire(since int64) {
	for w.head < len(w.buckets) && w.buckets[w.head].second < since {
		w.total -= w.buckets[w.head].count
		w.head++
	}
	// 前面清空的部分占到切片一半就回收，免得长窗口把全部历史都留在内存里。
	if w.head > 0 && w.head*2 >= len(w.buckets) {
		w.compact()
	}
}

// compact 把有效桶移到最前面，释放前面清空的部分。
func (w *tokenWindow) compact() {
	w.buckets = append(w.buckets[:0], w.buckets[w.head:]...)
	w.head = 0
}

// record 在指定那一秒的桶里计一次请求。
func (w *tokenWindow) record(second int64) {
	w.total++
	if !w.empty() {
		newest := &w.buckets[len(w.buckets)-1]
		// 过期清理依赖升序，时钟回拨不能破坏它，所以乱序的那一秒并入最新的桶。
		if newest.second >= second {
			newest.count++
			return
		}
	}
	w.buckets = append(w.buckets, secondBucket{second: second, count: 1})
}

// prune 清掉按这个令牌自己的窗口已不再计入的桶，并返回窗口是否已空、而且闲置够
// 久可以回收。
func (w *tokenWindow) prune(now time.Time, idleFor time.Duration) bool {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.expire(now.Add(-w.retain).Unix())
	if w.head > 0 {
		w.compact()
	}
	return w.empty() && now.Sub(w.lastUsed) >= idleFor
}

// cleanupLoop 定期清理过期的窗口和桶。
func (l *Limiter) cleanupLoop() {
	ticker := time.NewTicker(l.cleanupInterval)
	defer ticker.Stop()

	for {
		select {
		case <-l.done:
			return
		case <-ticker.C:
			l.cleanup()
		}
	}
}

// cleanup 让每个窗口按自己配置的时长过期，并回收清空的窗口，免得限速器在进程存
// 续期间，为见过的每个令牌一直留着一个窗口。
func (l *Limiter) cleanup() {
	now := time.Now()

	type trackedWindow struct {
		id     int64
		window *tokenWindow
	}

	l.mu.RLock()
	tracked := make([]trackedWindow, 0, len(l.windows))
	for id, window := range l.windows {
		tracked = append(tracked, trackedWindow{id: id, window: window})
	}
	l.mu.RUnlock()

	var reclaim []int64
	for _, entry := range tracked {
		if entry.window.prune(now, l.cleanupInterval) {
			reclaim = append(reclaim, entry.id)
		}
	}
	if len(reclaim) == 0 {
		return
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	for _, id := range reclaim {
		window, ok := l.windows[id]
		if !ok {
			continue
		}
		// 拿着 map 的锁再查一遍：清理之后可能又来了请求，这时丢掉窗口，刚计的数
		// 就没了。
		window.mu.Lock()
		if window.empty() {
			delete(l.windows, id)
		}
		window.mu.Unlock()
	}
}
