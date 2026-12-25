// Package metrics 维护控制台展示的进程内计数器。
package metrics

import (
	"sync"
	"sync/atomic"
	"time"
)

// sseRecentDisconnectWindow 是滚动统计断开次数的时间窗口。
const sseRecentDisconnectWindow = 10 * time.Minute

// disconnectBucket 记录一个整秒内的断开次数。
type disconnectBucket struct {
	second int64
	count  uint64
}

// Snapshot 是所有计数器的一次读数。计数器逐个读取，彼此之间可能差着几次更新。
type Snapshot struct {
	ActiveSSEStreams          uint64
	SSECompletedTotal         uint64
	SSEClientDisconnectsTotal uint64
	SSERecentDisconnects10m   uint64
	SSEUpstreamErrorsTotal    uint64
	LogQueueDepth             uint64
	LogWrittenTotal           uint64
	LogWriteBatchesTotal      uint64
	LogDroppedTotal           uint64
	LogWriteFailuresTotal     uint64
	SlowDBOperationsTotal     uint64

	CleanupActive                  bool
	CleanupRunsTotal               uint64
	CleanupErrorsTotal             uint64
	CleanupRowsClearedTotal        uint64
	CleanupBatchesTotal            uint64
	CleanupCurrentRowsCleared      uint64
	CleanupCurrentBatches          uint64
	CleanupLastStartedUnixSeconds  *int64
	CleanupLastFinishedUnixSeconds *int64
	CleanupLastDurationMs          *uint64
	CleanupLastRowsCleared         uint64
}

// Runtime 保存实时计数器，零值即可直接使用。
type Runtime struct {
	activeSSEStreams          atomic.Uint64
	sseCompletedTotal         atomic.Uint64
	sseClientDisconnectsTotal atomic.Uint64
	sseUpstreamErrorsTotal    atomic.Uint64
	logQueueDepth             atomic.Uint64
	logWrittenTotal           atomic.Uint64
	logWriteBatchesTotal      atomic.Uint64
	logDroppedTotal           atomic.Uint64
	logWriteFailuresTotal     atomic.Uint64
	slowDBOperationsTotal     atomic.Uint64

	cleanupActive                  atomic.Bool
	cleanupRunsTotal               atomic.Uint64
	cleanupErrorsTotal             atomic.Uint64
	cleanupRowsClearedTotal        atomic.Uint64
	cleanupBatchesTotal            atomic.Uint64
	cleanupCurrentRowsCleared      atomic.Uint64
	cleanupCurrentBatches          atomic.Uint64
	cleanupLastStartedUnixSeconds  atomic.Int64
	cleanupLastFinishedUnixSeconds atomic.Int64
	cleanupLastDurationMs          atomic.Uint64
	cleanupLastRowsCleared         atomic.Uint64

	recentMu sync.Mutex
	// recentSSEDisconnects 按整秒计数，不为每次断开保存时间戳。客户端反复打开又
	// 丢弃流的速度不受限制，以前窗口逐次记录，十分钟就攒下几百 MB 时间戳，而
	// 控制台只把它显示成一个整数。按秒计数后，条目数以窗口长度为限。
	recentSSEDisconnects []disconnectBucket
}

func New() *Runtime { return &Runtime{} }

func (r *Runtime) StartSSEStream() { r.activeSSEStreams.Add(1) }

// FinishSSEStream 将计数减一，减到零为止，不会回绕。
func (r *Runtime) FinishSSEStream() {
	for {
		current := r.activeSSEStreams.Load()
		if current == 0 {
			return
		}
		if r.activeSSEStreams.CompareAndSwap(current, current-1) {
			return
		}
	}
}

func (r *Runtime) RecordSSEComplete() { r.sseCompletedTotal.Add(1) }

func (r *Runtime) RecordSSEClientDisconnect() {
	r.sseClientDisconnectsTotal.Add(1)

	now := time.Now()
	r.recentMu.Lock()
	defer r.recentMu.Unlock()
	r.pruneRecentLocked(now)

	second := now.Unix()
	if last := len(r.recentSSEDisconnects) - 1; last >= 0 &&
		r.recentSSEDisconnects[last].second >= second {
		// 窗口要求桶按时间升序，时钟回拨也不能打乱，所以时间倒退的这次断开并入
		// 最新的桶。
		r.recentSSEDisconnects[last].count++
		return
	}
	r.recentSSEDisconnects = append(r.recentSSEDisconnects,
		disconnectBucket{second: second, count: 1})
}

func (r *Runtime) RecordSSEUpstreamError() { r.sseUpstreamErrorsTotal.Add(1) }

func (r *Runtime) RecordLogEnqueue() { r.logQueueDepth.Add(1) }

// RecordLogDequeue 从计数中减去 count，减到零为止，不会回绕。
func (r *Runtime) RecordLogDequeue(count uint64) {
	for {
		current := r.logQueueDepth.Load()
		next := uint64(0)
		if current > count {
			next = current - count
		}
		if r.logQueueDepth.CompareAndSwap(current, next) {
			return
		}
	}
}

func (r *Runtime) RecordLogWritten(count uint64) {
	if count == 0 {
		return
	}
	r.logWrittenTotal.Add(count)
	r.logWriteBatchesTotal.Add(1)
}

func (r *Runtime) RecordLogDrop() { r.logDroppedTotal.Add(1) }

func (r *Runtime) RecordLogWriteFailureCount(count uint64) { r.logWriteFailuresTotal.Add(count) }

func (r *Runtime) RecordSlowDBOperation() { r.slowDBOperationsTotal.Add(1) }

func (r *Runtime) BeginCleanup() {
	r.cleanupActive.Store(true)
	r.cleanupCurrentRowsCleared.Store(0)
	r.cleanupCurrentBatches.Store(0)
	r.cleanupLastStartedUnixSeconds.Store(time.Now().Unix())
	r.cleanupRunsTotal.Add(1)
}

func (r *Runtime) RecordCleanupBatch(rowsCleared uint64) {
	if rowsCleared == 0 {
		return
	}
	r.cleanupCurrentRowsCleared.Add(rowsCleared)
	r.cleanupRowsClearedTotal.Add(rowsCleared)
	r.cleanupCurrentBatches.Add(1)
	r.cleanupBatchesTotal.Add(1)
}

func (r *Runtime) FinishCleanup(success bool, duration time.Duration) {
	if !success {
		r.cleanupErrorsTotal.Add(1)
	}
	r.cleanupLastFinishedUnixSeconds.Store(time.Now().Unix())
	r.cleanupLastDurationMs.Store(uint64(duration.Milliseconds()))
	r.cleanupLastRowsCleared.Store(r.cleanupCurrentRowsCleared.Load())
	r.cleanupActive.Store(false)
}

// Snapshot 先清理断开次数的滚动窗口，再读取所有计数器。
func (r *Runtime) Snapshot() Snapshot {
	r.recentMu.Lock()
	r.pruneRecentLocked(time.Now())
	var recentDisconnects uint64
	for _, bucket := range r.recentSSEDisconnects {
		recentDisconnects += bucket.count
	}
	r.recentMu.Unlock()

	return Snapshot{
		ActiveSSEStreams:          r.activeSSEStreams.Load(),
		SSECompletedTotal:         r.sseCompletedTotal.Load(),
		SSEClientDisconnectsTotal: r.sseClientDisconnectsTotal.Load(),
		SSERecentDisconnects10m:   recentDisconnects,
		SSEUpstreamErrorsTotal:    r.sseUpstreamErrorsTotal.Load(),
		LogQueueDepth:             r.logQueueDepth.Load(),
		LogWrittenTotal:           r.logWrittenTotal.Load(),
		LogWriteBatchesTotal:      r.logWriteBatchesTotal.Load(),
		LogDroppedTotal:           r.logDroppedTotal.Load(),
		LogWriteFailuresTotal:     r.logWriteFailuresTotal.Load(),
		SlowDBOperationsTotal:     r.slowDBOperationsTotal.Load(),

		CleanupActive:                  r.cleanupActive.Load(),
		CleanupRunsTotal:               r.cleanupRunsTotal.Load(),
		CleanupErrorsTotal:             r.cleanupErrorsTotal.Load(),
		CleanupRowsClearedTotal:        r.cleanupRowsClearedTotal.Load(),
		CleanupBatchesTotal:            r.cleanupBatchesTotal.Load(),
		CleanupCurrentRowsCleared:      r.cleanupCurrentRowsCleared.Load(),
		CleanupCurrentBatches:          r.cleanupCurrentBatches.Load(),
		CleanupLastStartedUnixSeconds:  nonZeroInt64(r.cleanupLastStartedUnixSeconds.Load()),
		CleanupLastFinishedUnixSeconds: nonZeroInt64(r.cleanupLastFinishedUnixSeconds.Load()),
		CleanupLastDurationMs:          nonZeroUint64(r.cleanupLastDurationMs.Load()),
		CleanupLastRowsCleared:         r.cleanupLastRowsCleared.Load(),
	}
}

// pruneRecentLocked 丢弃已滑出窗口的断开记录。调用方必须持有 recentMu。
func (r *Runtime) pruneRecentLocked(now time.Time) {
	cutoff := now.Add(-sseRecentDisconnectWindow).Unix()
	dropped := 0
	for dropped < len(r.recentSSEDisconnects) &&
		r.recentSSEDisconnects[dropped].second < cutoff {
		dropped++
	}
	if dropped == 0 {
		return
	}
	// 窗口每秒最多一个桶，把留下的桶挪到最前面开销很小，也免得切片在底层数组里
	// 不断后移。
	r.recentSSEDisconnects = append(r.recentSSEDisconnects[:0],
		r.recentSSEDisconnects[dropped:]...)
}

func nonZeroInt64(value int64) *int64 {
	if value <= 0 {
		return nil
	}
	return &value
}

func nonZeroUint64(value uint64) *uint64 {
	if value == 0 {
		return nil
	}
	return &value
}
