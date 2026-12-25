package metrics

import (
	"testing"
	"time"
)

func TestRecentDisconnectsAreCountedPerSecondNotPerEvent(t *testing.T) {
	runtime := New()

	// 客户端反复打开又丢弃流的速度不受限制。以前窗口为每次断开存一个时间戳，
	// 十分钟就有几百 MB，而界面上只显示成一个整数。
	const disconnects = 20000
	for range disconnects {
		runtime.RecordSSEClientDisconnect()
	}

	snapshot := runtime.Snapshot()
	if snapshot.SSEClientDisconnectsTotal != disconnects {
		t.Errorf("total = %d, want %d", snapshot.SSEClientDisconnectsTotal, disconnects)
	}
	if snapshot.SSERecentDisconnects10m != disconnects {
		t.Errorf("recent = %d, want %d", snapshot.SSERecentDisconnects10m, disconnects)
	}

	runtime.recentMu.Lock()
	buckets := len(runtime.recentSSEDisconnects)
	runtime.recentMu.Unlock()

	// 每秒一个桶，所以不论断开多少次，桶数都不会超过窗口长度。
	if maxBuckets := int(sseRecentDisconnectWindow/time.Second) + 1; buckets > maxBuckets {
		t.Errorf("held %d buckets for %d disconnects, want at most %d",
			buckets, disconnects, maxBuckets)
	}
}

func TestDisconnectsLeaveTheWindowWhenItSlides(t *testing.T) {
	runtime := New()
	runtime.RecordSSEClientDisconnect()

	// 直接把已记录的桶改旧，让它落到窗口之外，不用真等一个窗口的时间。
	runtime.recentMu.Lock()
	for i := range runtime.recentSSEDisconnects {
		runtime.recentSSEDisconnects[i].second -= int64(sseRecentDisconnectWindow/time.Second) + 60
	}
	runtime.recentMu.Unlock()

	snapshot := runtime.Snapshot()
	if snapshot.SSERecentDisconnects10m != 0 {
		t.Errorf("recent = %d, want the window to have slid past it",
			snapshot.SSERecentDisconnects10m)
	}
	// 累计总数不是窗口统计，必须保留。
	if snapshot.SSEClientDisconnectsTotal != 1 {
		t.Errorf("total = %d, want 1", snapshot.SSEClientDisconnectsTotal)
	}
}
