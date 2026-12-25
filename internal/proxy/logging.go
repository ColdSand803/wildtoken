package proxy

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/liguangsheng/wildtoken/internal/apperr"
	"github.com/liguangsheng/wildtoken/internal/db"
	"github.com/liguangsheng/wildtoken/internal/logbody"
	"github.com/liguangsheng/wildtoken/internal/models"
	"github.com/liguangsheng/wildtoken/internal/quota"
)

const (
	slowDBOperationThreshold    = time.Second
	logWriteMaxAttempts         = 5
	logWriteRetryBaseDelay      = 50 * time.Millisecond
	logWriteBatchSize           = 20
	logWriteBatchInterval       = 50 * time.Millisecond
	logWriteTimeout             = 15 * time.Second
	carriedUsageRetryInterval   = 5 * time.Second
	logEventChannelCapacity     = 1024
	cleanupStartupDelay         = 120 * time.Second
	logBodyCleanupInterval      = 60 * time.Second
	logRetentionCleanupInterval = 3600 * time.Second
	incrementalVacuumMaxPages   = 4096

	// logWriteBatchBytes 限制一批日志携带的正文字节数，免得几份大正文长时间
	// 占着写锁。
	logWriteBatchBytes = 64 << 20
	// logQueueBodyBudget 限制排队日志的正文总字节数。排队的快照会让请求的缓冲区
	// 一直占着内存，而队列能放几百条，所以超出之后正文只留长度。
	logQueueBodyBudget = 256 << 20
	// chunkCollectionInterval 隔开相邻两次块回收，因为每次都要读完所有正文记录
	// 和所有块的 id。
	chunkCollectionInterval = 10 * time.Minute
)

// LogEntry 是一个转发请求的结构化记录。
type LogEntry struct {
	Method              string
	Path                string
	DownstreamTokenID   *int64
	DownstreamTokenName *string
	// ClientIP 是调用方的地址，从转发头里取，没有就退回 socket 对端的地址。确定
	// 不了时为 nil。
	ClientIP   *string
	ClientType *string
	// DeclaredClient 是 X-Real-Client 里声明的客户端，调用方没声明时为 nil。
	DeclaredClient            *string
	UpstreamID                *int64
	UpstreamName              *string
	UpstreamKeyID             int64
	UpstreamKeyName           string
	Model                     *string
	RequestModel              *string
	UpstreamModel             *string
	ReasoningEffort           *string
	UpstreamReasoningEffort   *string
	ResponseReasoningEffort   *string
	Stream                    bool
	StatusCode                *int32
	PromptTokens              *int32
	CompletionTokens          *int32
	TotalTokens               *int32
	PromptCachedTokens        *int32
	CacheCreationTokens       *int32
	CompletionReasoningTokens *int32
	FirstTokenMs              *int32
	DurationMs                *int32
	Error                     *string
	// RequestID 把同一个下游请求的多行日志串在一起：失败的各次尝试，加上记录
	// 最终结果的那一行。0 表示不设置。
	RequestID int64
	// Retried 标记失败后由另一次尝试取代的那次尝试。统计请求数时跳过它，统计它
	// 用过的渠道时仍然算上。
	Retried bool
	// 捕获的快照。一份快照可以填几个位置，也可以用在几条日志里：重试的请求，
	// 每次尝试记的都是同一份请求。
	DownstreamRequest  *logbody.Snapshot
	UpstreamRequest    *logbody.Snapshot
	UpstreamResponse   *logbody.Snapshot
	DownstreamResponse *logbody.Snapshot
}

// snapshots 按正文记录的顺序列出这条日志的快照。
func (e *LogEntry) snapshots() [logbody.SlotCount]*logbody.Snapshot {
	return [logbody.SlotCount]*logbody.Snapshot{
		e.DownstreamRequest, e.UpstreamRequest, e.UpstreamResponse, e.DownstreamResponse,
	}
}

// bodyBytes 是这条日志在内存里占着多少字节的正文。两份快照共用的缓冲区只算一次，
// 请求没改写时就是这样。
func (e *LogEntry) bodyBytes() int {
	total := 0
	snapshots := e.snapshots()
	for i, snapshot := range snapshots {
		if snapshot.BodyBytes() == 0 {
			continue
		}
		shared := false
		for _, other := range snapshots[:i] {
			if other == nil || other.Body == nil {
				continue
			}
			a, b := snapshot.Body.Data, other.Body.Data
			if snapshot.Body == other.Body || (len(a) > 0 && len(a) == len(b) && &a[0] == &b[0]) {
				shared = true
				break
			}
		}
		if !shared {
			total += snapshot.BodyBytes()
		}
	}
	return total
}

// withoutBodies 返回这条日志的副本，正文只留长度。原本共用一份快照的位置，替换
// 后仍然共用；原来的快照不动，别的日志可能还在用。
func (e LogEntry) withoutBodies() LogEntry {
	replaced := map[*logbody.Snapshot]*logbody.Snapshot{}
	strip := func(snapshot *logbody.Snapshot) *logbody.Snapshot {
		if snapshot == nil {
			return nil
		}
		if replacement, ok := replaced[snapshot]; ok {
			return replacement
		}
		replaced[snapshot] = snapshot.WithoutBody()
		return replaced[snapshot]
	}
	e.DownstreamRequest = strip(e.DownstreamRequest)
	e.UpstreamRequest = strip(e.UpstreamRequest)
	e.UpstreamResponse = strip(e.UpstreamResponse)
	e.DownstreamResponse = strip(e.DownstreamResponse)
	return e
}

// LogStreamEvent 通知控制台：有一行请求日志已经提交，可以查看了。
//
// 分页和详情仍以数据库为准。事件只带列表用的精简行，不含请求和响应正文。
type LogStreamEvent struct {
	Log       models.RequestLogOut `json:"log"`
	RecentRPM *int64               `json:"recent_rpm,omitempty"`
	RecentTPM *int64               `json:"recent_tpm,omitempty"`
}

// LogMetricsRecorder 是日志写入器要上报的那部分指标。
type LogMetricsRecorder interface {
	RecordLogEnqueue()
	RecordLogDequeue(count uint64)
	RecordLogWritten(count uint64)
	RecordLogDrop()
	RecordLogWriteFailureCount(count uint64)
	RecordSlowDBOperation()
	BeginCleanup()
	RecordCleanupBatch(rowsCleared uint64)
	FinishCleanup(success bool, duration time.Duration)
}

type persistedLogRecord struct {
	event  LogStreamEvent
	second int64
}

// LogWriter 把请求日志攒成批，交给单独一个后台写入器，转发请求因此永远不用等
// SQLite 的写锁。
type LogWriter struct {
	entries chan LogEntry
	metrics LogMetricsRecorder
	events  *eventBroker
	quotas  *quota.Tracker
	done    chan struct{}
	// closeMu 让关闭队列和往队列放日志互斥。往已关闭的 channel 发送会 panic，
	// select 的 default 分支也防不住；而服务器不再等待、却还在跑的流，会在关停
	// 开始之后才来放日志。
	closeMu   sync.RWMutex
	closed    bool
	closeOnce sync.Once

	// queuedBodyBytes 统计队列里的日志占着多少字节的正文，上限是
	// logQueueBodyBudget。
	queuedBodyBytes atomic.Int64
	liveRate        logRateWindow

	// carried 按令牌记录结转的用量，它们的日志行已丢弃或提交失败。库里的累计值
	// 还欠着这些用量，由后面的批单独补上；在那之前一直预占着额度。
	carriedMu sync.Mutex
	carried   map[int64]int64
}

// NewLogWriter 启动后台写入器。调用 Close 才会停，队列也由 Close 排空；取消 ctx
// 不会让它停下，也不会打断正在写的一批，每次写入由 logWriteTimeout 限时。
func NewLogWriter(ctx context.Context, database *sql.DB, metrics LogMetricsRecorder,
	queueCapacity int, quotas *quota.Tracker) *LogWriter {
	writer := &LogWriter{
		entries: make(chan LogEntry, max(queueCapacity, 1)),
		metrics: metrics,
		events:  newEventBroker(),
		quotas:  quotas,
		done:    make(chan struct{}),
	}
	go writer.run(ctx, database)
	return writer
}

// Schedule 把日志放进队列，队列已满或已关闭时丢弃。
//
// 宁可丢一条日志，也不让转发请求等写入器。
func (w *LogWriter) Schedule(entry LogEntry) {
	w.metrics.RecordLogEnqueue()

	// 发送期间一直持有这把锁，队列就不会中途关闭。
	w.closeMu.RLock()
	defer w.closeMu.RUnlock()

	if w.closed {
		w.metrics.RecordLogDequeue(1)
		w.metrics.RecordLogDrop()
		slog.Warn("request log queue closed; dropping request log")
		w.carryDropped(entry)
		return
	}

	// 日志行提交之前，库里的累计值还少算这笔用量，所以先预占令牌的额度。预占要
	// 在发送之前做：放在后面的话，写入器可能立刻就提交，去结清一笔还不存在的
	// 预占；之后补上的预占就永远留着，令牌会提前被拒，直到重启。
	tokenID, used, metered := quotaUsage(entry)
	if metered {
		w.quotas.Meter(tokenID, used)
	}

	// 一下子来很多大请求时，不能让它们的缓冲区堆在内存里等写入器。超出上限后
	// 正文只留长度，日志行和它带的用量照样写入。
	size := int64(entry.bodyBytes())
	if size > 0 && w.queuedBodyBytes.Add(size) > logQueueBodyBudget {
		w.queuedBodyBytes.Add(-size)
		entry, size = entry.withoutBodies(), 0
		slog.Warn("request log queue holds too many body bytes; logging only the body lengths")
	}

	select {
	case w.entries <- entry:
	default:
		w.queuedBodyBytes.Add(-size)
		w.metrics.RecordLogDequeue(1)
		w.metrics.RecordLogDrop()
		slog.Warn("request log queue full; dropping request log")
		// 已经预占过，由后面的批记入并结清。
		if metered {
			w.carry(tokenID, used)
		}
	}
}

// carryDropped 把不会写入的日志带的用量结转下来。
//
// 用量跟着日志行一起丢掉的话，令牌在高负载下照样花，额度却看不到：网关越忙，漏
// 计越多。
func (w *LogWriter) carryDropped(entry LogEntry) {
	tokenID, used, ok := quotaUsage(entry)
	if !ok {
		return
	}
	w.quotas.Meter(tokenID, used)
	w.carry(tokenID, used)
}

func (w *LogWriter) carry(tokenID, used int64) {
	w.carriedMu.Lock()
	defer w.carriedMu.Unlock()
	if w.carried == nil {
		w.carried = map[int64]int64{}
	}
	w.carried[tokenID] = addLogUsage(w.carried[tokenID], used)
}

func addLogUsage(previous, used int64) int64 {
	return min(previous, math.MaxInt64-used) + used
}

func logQuotaTotals(entries []LogEntry, carried map[int64]int64) map[int64]int64 {
	totals := make(map[int64]int64, len(carried))
	for id, used := range carried {
		totals[id] = used
	}
	for _, entry := range entries {
		if id, used, ok := quotaUsage(entry); ok {
			totals[id] = addLogUsage(totals[id], used)
		}
	}
	return totals
}

// takeCarried 把欠着的用量全部交给一个批。
func (w *LogWriter) takeCarried() map[int64]int64 {
	w.carriedMu.Lock()
	defer w.carriedMu.Unlock()
	carried := w.carried
	w.carried = nil
	return carried
}

// quotaUsage 给出一条日志计入哪个令牌的额度、计多少。
//
// 什么算用量只在这里定义，入队时的预占和提交时的增量因此绝不会对不上。
func quotaUsage(entry LogEntry) (tokenID int64, used int64, ok bool) {
	if entry.DownstreamTokenID == nil || entry.TotalTokens == nil || *entry.TotalTokens <= 0 {
		return 0, 0, false
	}
	return *entry.DownstreamTokenID, int64(*entry.TotalTokens), true
}

// Subscribe 返回一份已提交日志行的订阅，由 Close 释放。
func (w *LogWriter) Subscribe() *LogSubscription {
	return w.events.subscribe()
}

// Close 停止接收日志，并等排队的日志写完。
func (w *LogWriter) Close() { w.CloseWithin(0) }

// CloseWithin 停止接收日志，最多等 limit 让队列排空，返回是否排完。limit 为
// 0 时一直等下去。
//
// 关停需要这个时限。数据库不再响应时，每批最多会耗掉一个 logWriteTimeout；队列
// 满时批数很多，加起来要好几分钟，早就过了管理员以为进程该退出的时候。放弃等待
// 会丢掉还在排队的行，结果和进程被杀一样，但至少先试过。
func (w *LogWriter) CloseWithin(limit time.Duration) bool {
	w.closeOnce.Do(func() {
		w.closeMu.Lock()
		w.closed = true
		w.closeMu.Unlock()
		close(w.entries)
	})

	if limit <= 0 {
		<-w.done
		return true
	}

	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-w.done:
		return true
	case <-timer.C:
		slog.Error("request log queue did not drain before shutdown gave up",
			"waited", limit)
		return false
	}
}

func (w *LogWriter) run(ctx context.Context, database *sql.DB) {
	defer close(w.done)

	// 结转的用量通常搭下一批写入；没有新的批时，由这个定时器触发。
	carriedRetry := time.NewTicker(carriedUsageRetryInterval)
	defer carriedRetry.Stop()

	batch := make([]LogEntry, 0, logWriteBatchSize)
	for {
		var entry LogEntry
		var ok bool
		select {
		case entry, ok = <-w.entries:
		case <-carriedRetry.C:
			w.flush(ctx, database, nil)
			continue
		}
		if !ok {
			w.flush(ctx, database, nil)
			return
		}
		batch = append(batch, entry)
		batchBytes := entry.bodyBytes()

		// 继续收集日志，直到一批装满或窗口结束，让集中到来的日志在一个事务里提交。
		flushDeadline := time.NewTimer(logWriteBatchInterval)
		channelClosed := false
	collect:
		for len(batch) < logWriteBatchSize && batchBytes < logWriteBatchBytes {
			select {
			case <-flushDeadline.C:
				break collect
			case next, stillOpen := <-w.entries:
				if !stillOpen {
					channelClosed = true
					break collect
				}
				batch = append(batch, next)
				batchBytes += next.bodyBytes()
			}
		}
		flushDeadline.Stop()

		entries := batch
		batch = make([]LogEntry, 0, logWriteBatchSize)
		w.flush(ctx, database, entries)

		if channelClosed {
			return
		}
	}
}

func (w *LogWriter) flush(ctx context.Context, database *sql.DB, entries []LogEntry) {
	entryCount := uint64(len(entries))
	w.metrics.RecordLogDequeue(entryCount)
	// 这些正文已经出队，不再计入队列的字节上限。
	for i := range entries {
		w.queuedBodyBytes.Add(-int64(entries[i].bodyBytes()))
	}

	carried := w.takeCarried()
	if len(entries) == 0 && len(carried) == 0 {
		return
	}

	// 关停会取消后台任务的 context，但它打断的这一批仍要写进数据库：额度增量
	// 就在这些行里，关停途中放弃写入，等于把用量白白还给令牌。写入卡住时由超时
	// 兜底，不会一直拖着关停。
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), logWriteTimeout)
	defer cancel()

	startedAt := time.Now()
	prepared := prepareLogBatch(writeCtx, database, entries)
	totals := logQuotaTotals(entries, carried)
	records, err := insertLogBatchWithRetry(writeCtx, database, entries, prepared, totals)
	if err != nil {
		w.metrics.RecordLogWriteFailureCount(entryCount)
		slog.Error("failed to persist request logs", "error", err, "entry_count", entryCount)

		// 日志行丢了，但它们带的用量没丢：仍然预占着，交给后面的批单独记入。
		for tokenID, used := range totals {
			w.carry(tokenID, used)
		}
	} else {
		// 已经提交，库里的累计值包含了它，预占可以结清。
		for tokenID, used := range totals {
			w.quotas.Settle(tokenID, used)
		}
		w.metrics.RecordLogWritten(entryCount)
		w.publish(writeCtx, database, records)
	}
	if time.Since(startedAt) >= slowDBOperationThreshold {
		w.metrics.RecordSlowDBOperation()
	}
}

// publish 把已提交的日志行通知给订阅者。
//
// insertLogBatchWithRetry 要等 SQLite 事务提交后才返回。绝不要在 Schedule 里
// 发布，否则丢弃或回滚的行可能出现在控制台的实时日志里。
func (w *LogWriter) publish(ctx context.Context, database *sql.DB, records []persistedLogRecord) {
	if len(records) == 0 {
		return
	}
	if !w.events.hasSubscribers() {
		w.liveRate = logRateWindow{}
		return
	}

	var recentRate *db.RecentLogRate
	if rate, err := w.liveRate.advance(ctx, database, time.Now().Unix(), records); err == nil {
		recentRate = &rate
	} else {
		slog.Warn("failed to calculate recent log rate for live log event", "error", err)
	}

	for _, record := range records {
		event := record.event
		if recentRate != nil {
			requestCount := recentRate.RequestCount
			totalTokens := recentRate.TotalTokens
			event.RecentRPM = &requestCount
			event.RecentTPM = &totalTokens
		}
		w.events.publish(event)
	}
}

// prepareLogBatch 给一批日志的正文切块、算哈希，并压缩库里还没有的块。它在写
// 事务之前运行，占着写锁时只做插入；重试时沿用它的结果。
func prepareLogBatch(ctx context.Context, database *sql.DB, entries []LogEntry) []*logbody.Prepared {
	chunks := logbody.NewBatch()
	prepared := make([]*logbody.Prepared, len(entries))
	for i := range entries {
		prepared[i] = chunks.Prepare(entries[i].snapshots())
	}
	// 这次查找只是提示：事务里发现缺哪些块，会当场压缩，所以这里失败只多花时间，
	// 不会丢日志行。
	if err := db.PackNewChunks(ctx, database, chunks.Chunks()); err != nil {
		slog.Warn("looking up stored log chunks failed", "error", err)
	}
	return prepared
}

func insertLogBatchWithRetry(ctx context.Context, database *sql.DB, entries []LogEntry,
	prepared []*logbody.Prepared, totals map[int64]int64) ([]persistedLogRecord, error) {
	if len(entries) == 0 && len(totals) == 0 {
		return nil, nil
	}

	for attempt := 0; ; attempt++ {
		records, err := insertLogBatch(ctx, database, entries, prepared, totals)
		if err == nil {
			return records, nil
		}
		if !isDatabaseLocked(err) || attempt+1 >= logWriteMaxAttempts {
			return nil, err
		}
		delay := logWriteRetryBaseDelay << min(attempt, 4)
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(delay):
		}
	}
}

// isDatabaseLocked 判断写入失败是否因为抢不到锁，这种失败值得重试。
func isDatabaseLocked(err error) bool {
	var appErr *apperr.AppError
	if errors.As(err, &appErr) {
		err = appErr.Unwrap()
	}
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "database is locked") ||
		strings.Contains(err.Error(), "SQLITE_BUSY")
}

// insertLogBatch 在一个事务里写入一批日志行、它们的快照和额度用量。prepared 是
// 每条日志的快照，已由 prepareLogBatch 切好块。
func insertLogBatch(ctx context.Context, database *sql.DB, entries []LogEntry,
	prepared []*logbody.Prepared, totals map[int64]int64) ([]persistedLogRecord, error) {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return nil, apperr.Database(err)
	}
	defer tx.Rollback()
	payloads := db.NewPayloadStore(tx)
	defer payloads.Close()

	records := make([]persistedLogRecord, 0, len(entries))
	usage := db.UsageTally{}
	// 这一批的首尾 id，在本事务内连续，供 stats_hourly 用。
	var firstID, lastID int64
	for i, entry := range entries {
		now := time.Now().UTC()
		createdAt := now.Format(models.TimestampFormat)
		streamInt := int32(0)
		if entry.Stream {
			streamInt = 1
		}
		clientType := "unknown"
		if entry.ClientType != nil {
			clientType = *entry.ClientType
		}

		// 令牌和渠道的 id 是请求开始时查到的，之后这两行都可能已经删除。悬空的 id
		// 会违反外键，让整批回滚，连带其他令牌的日志行和额度增量。所以父行不在时
		// 存 NULL：要是日志行写得早些，ON DELETE SET NULL 留下的也是 NULL。
		result, err := tx.ExecContext(ctx, `INSERT INTO request_logs
        (method, path, downstream_token_id, downstream_token_name, client_ip,
         client_type, declared_client,
         upstream_id, upstream_name, upstream_key_id, upstream_key_name,
         model, request_model, upstream_model,
         reasoning_effort, upstream_reasoning_effort, response_reasoning_effort,
         stream, status_code,
         prompt_tokens, completion_tokens, total_tokens,
         prompt_cached_tokens, cache_creation_tokens, completion_reasoning_tokens,
         duration_ms, first_token_ms, error, request_id, retried, created_at)
    VALUES (?, ?, (SELECT id FROM api_tokens WHERE id = ?), ?, ?, ?, ?,
            (SELECT id FROM upstreams WHERE id = ?),
            ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			entry.Method, entry.Path, entry.DownstreamTokenID, entry.DownstreamTokenName,
			entry.ClientIP,
			clientType, entry.DeclaredClient, entry.UpstreamID, entry.UpstreamName,
			entry.UpstreamKeyID, entry.UpstreamKeyName, entry.Model,
			entry.RequestModel, entry.UpstreamModel, entry.ReasoningEffort,
			entry.UpstreamReasoningEffort,
			entry.ResponseReasoningEffort, streamInt, entry.StatusCode,
			entry.PromptTokens, entry.CompletionTokens, entry.TotalTokens,
			entry.PromptCachedTokens, entry.CacheCreationTokens,
			entry.CompletionReasoningTokens, entry.DurationMs, entry.FirstTokenMs,
			entry.Error, nullableID(entry.RequestID), entry.Retried, createdAt)
		if err != nil {
			return nil, apperr.Database(err)
		}
		logID, err := result.LastInsertId()
		if err != nil {
			return nil, apperr.Database(err)
		}
		if firstID == 0 {
			firstID = logID
		}
		lastID = logID

		if err := payloads.Stage(ctx, logID, prepared[i], false); err != nil {
			return nil, err
		}
		usage.Add(now, entry.StatusCode, entry.TotalTokens, entry.Retried)

		records = append(records, persistedLogRecord{
			second: now.Unix(),
			event: LogStreamEvent{
				Log: models.RequestLogOut{
					ID:                        logID,
					CreatedAt:                 createdAt,
					Method:                    entry.Method,
					Path:                      entry.Path,
					DownstreamTokenID:         entry.DownstreamTokenID,
					DownstreamTokenName:       entry.DownstreamTokenName,
					ClientIP:                  entry.ClientIP,
					ClientType:                clientType,
					DeclaredClient:            entry.DeclaredClient,
					UpstreamID:                entry.UpstreamID,
					UpstreamName:              entry.UpstreamName,
					Model:                     entry.Model,
					RequestModel:              entry.RequestModel,
					UpstreamModel:             entry.UpstreamModel,
					ReasoningEffort:           entry.ReasoningEffort,
					UpstreamReasoningEffort:   entry.UpstreamReasoningEffort,
					ResponseReasoningEffort:   entry.ResponseReasoningEffort,
					Stream:                    streamInt,
					StatusCode:                entry.StatusCode,
					PromptTokens:              entry.PromptTokens,
					CompletionTokens:          entry.CompletionTokens,
					TotalTokens:               entry.TotalTokens,
					PromptCachedTokens:        entry.PromptCachedTokens,
					CacheCreationTokens:       entry.CacheCreationTokens,
					CompletionReasoningTokens: entry.CompletionReasoningTokens,
					DurationMs:                entry.DurationMs,
					FirstTokenMs:              entry.FirstTokenMs,
					Error:                     entry.Error,
					RequestID:                 int64PtrOrNil(entry.RequestID),
					Retried:                   entry.Retried,
				},
			},
		})
	}

	if err := payloads.Flush(ctx); err != nil {
		return nil, err
	}
	if err := db.AddLogTokenUsage(ctx, tx, totals); err != nil {
		return nil, err
	}

	// 用量日历和看板的每小时累计，跟它们统计的日志行一起提交。
	if err := db.AddUsage(ctx, tx, usage); err != nil {
		return nil, err
	}
	if firstID != 0 {
		if err := db.AddStats(ctx, tx, firstID, lastID); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, apperr.Database(err)
	}
	return records, nil
}

// nullableID 把未设置的 id 存成 NULL，不存 0。
func nullableID(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

func int64PtrOrNil(id int64) *int64 {
	if id == 0 {
		return nil
	}
	return &id
}

// eventBroker 把已提交的日志行分发给控制台的 SSE 订阅者。
type eventBroker struct {
	mu          sync.Mutex
	subscribers map[int64]*LogSubscription
	nextID      int64
}

// LogSubscription 是一个控制台对已提交日志行的订阅。
type LogSubscription struct {
	broker *eventBroker
	id     int64
	events chan LogStreamEvent
	// missed 在 publish 因订阅者没有空位而丢弃事件时置位。
	missed atomic.Bool
}

func newEventBroker() *eventBroker {
	return &eventBroker{subscribers: map[int64]*LogSubscription{}}
}

func (b *eventBroker) hasSubscribers() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.subscribers) != 0
}

func (b *eventBroker) subscribe() *LogSubscription {
	b.mu.Lock()
	defer b.mu.Unlock()

	subscription := &LogSubscription{
		broker: b,
		id:     b.nextID,
		events: make(chan LogStreamEvent, logEventChannelCapacity),
	}
	b.nextID++
	b.subscribers[subscription.id] = subscription
	return subscription
}

// Events 持续送出已提交的日志行，直到 Close。
func (s *LogSubscription) Events() <-chan LogStreamEvent { return s.events }

// TakeMissed 判断从上次调用到现在有没有丢过日志行。丢掉的行不会补发，控制台改为
// 从数据库重新加载。
func (s *LogSubscription) TakeMissed() bool { return s.missed.Swap(false) }

// Close 停止投递，并关闭 Events 返回的 channel。重复调用什么都不做。
func (s *LogSubscription) Close() {
	s.broker.mu.Lock()
	defer s.broker.mu.Unlock()
	if _, ok := s.broker.subscribers[s.id]; ok {
		delete(s.broker.subscribers, s.id)
		close(s.events)
	}
}

// publish 投递时不阻塞。跟不上的订阅者会丢掉这个事件，不拖住写入器，并记下它
// 需要重新加载：始终以数据库为准。
func (b *eventBroker) publish(event LogStreamEvent) {
	b.mu.Lock()
	defer b.mu.Unlock()

	for _, subscription := range b.subscribers {
		select {
		case subscription.events <- event:
		default:
			subscription.missed.Store(true)
		}
	}
}

// ── 快照 ─────────────────────────────────────────────────────────────────────

// SnapshotRequest 捕获一个请求：方法、url 和脱敏后的请求头作为元数据，正文最多
// 留 bodyMaxBytes 字节。
func SnapshotRequest(method, url string, headers map[string]string, body []byte,
	bodyMaxBytes int) *logbody.Snapshot {
	return requestSnapshot(method, url, headers, captureRequestBody(body, bodyMaxBytes))
}

func requestSnapshot(method, url string, headers map[string]string, body *logbody.Body) *logbody.Snapshot {
	return &logbody.Snapshot{Body: body, Meta: mustMarshalSnapshot(map[string]any{
		"method":  method,
		"url":     url,
		"headers": redactHeaders(headers),
	})}
}

// SnapshotResponse 捕获一个响应：状态码和脱敏后的响应头作为元数据，正文最多留
// bodyMaxBytes 字节。
func SnapshotResponse(status int, headers map[string]string, body []byte,
	bodyMaxBytes int) *logbody.Snapshot {
	length := -1
	if body != nil {
		length = len(body)
	}
	return SnapshotResponseWithBodyLength(status, headers, body, length, bodyMaxBytes)
}

// SnapshotResponseWithBodyLength 用一段有上限的正文前缀捕获响应，同时保留原
// 响应的长度。bodyByteLength 为负，表示前缀就是完整正文。
func SnapshotResponseWithBodyLength(status int, headers map[string]string, body []byte,
	bodyByteLength, bodyMaxBytes int) *logbody.Snapshot {
	snapshot := &logbody.Snapshot{Meta: mustMarshalSnapshot(map[string]any{
		"status_code": status,
		"status":      status,
		"headers":     redactHeaders(headers),
	})}
	if body != nil {
		length := bodyByteLength
		if length < 0 {
			length = len(body)
		}
		snapshot.Body = logbody.CaptureBody(body, bodyMaxBytes, length)
	}
	return snapshot
}

// mustMarshalSnapshot 序列化快照元数据，元数据只用一定能序列化的类型。这里失败
// 只可能是代码写错，所以退回空对象，不让正在记日志的请求跟着失败。
func mustMarshalSnapshot(snapshot map[string]any) json.RawMessage {
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		slog.Error("could not serialize a log snapshot", "error", err)
		return json.RawMessage(`{}`)
	}
	return encoded
}

func redactHeaders(headers map[string]string) map[string]string {
	redacted := make(map[string]string, len(headers))
	for name, value := range headers {
		if IsSensitiveHeaderName(name) {
			redacted[name] = "***REDACTED***"
			continue
		}
		redacted[name] = value
	}
	return redacted
}

// ── 后台清理 ────────────────────────────────────────────────────────────────

// RunCleanupLoop 让存有完整正文的日志维持在设定的条数附近，每十分钟回收一次清掉
// 正文后没人用的块，每小时做一次较重的保留期清理。
//
// 运行策略通过函数读取，不用共享锁：循环总能看到控制台最新的改动，又不必持有这
// 份设置。
func RunCleanupLoop(ctx context.Context, database *sql.DB, settings func() models.RuntimeSettings,
	metrics LogMetricsRecorder) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(cleanupStartupDelay):
	}

	ticker := time.NewTicker(logBodyCleanupInterval)
	defer ticker.Stop()
	nextRetentionCleanup := time.Now()
	nextChunkCollection := time.Now()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		now := time.Now()
		var steps CleanupSteps
		if !now.Before(nextRetentionCleanup) {
			steps.Retention = true
			nextRetentionCleanup = now.Add(logRetentionCleanupInterval)
		}
		if !now.Before(nextChunkCollection) {
			steps.Chunks = true
			nextChunkCollection = now.Add(chunkCollectionInterval)
		}

		current := settings()
		RunCleanupPass(ctx, database, &current, metrics, steps)
	}
}

// CleanupSteps 说明这一轮清理要做哪些较重的步骤。超出保留条数的正文每轮都清，不
// 在此列。
type CleanupSteps struct {
	// Retention 删除超过保留期的日志，连同只有它们引用的快照元数据。
	Retention bool
	// Chunks 删除已经没有日志引用的正文块。
	Chunks bool
}

// RunCleanupPass 执行一轮清理。
func RunCleanupPass(ctx context.Context, database *sql.DB, settings *models.RuntimeSettings,
	metrics LogMetricsRecorder, steps CleanupSteps) {
	cleanupStartedAt := time.Now()
	cleanupSucceeded := true
	metrics.BeginCleanup()

	// 被关停打断的一轮，既不算成功也不算故障：只记下停下的原因，剩下的活等下次
	// 启动接着做。算成错误，每次重启都像清理失败；算成成功，就是把没做完的活
	// 说成做完了。
	if _, err := db.ClearOldLogBodies(ctx, database, settings.LogBodyKeepCount, metrics); err != nil {
		if errors.Is(err, context.Canceled) {
			slog.Info("log body cleanup stopped for shutdown")
			return
		}
		cleanupSucceeded = false
		slog.Error("clearing old log bodies failed", "error", err)
	}

	if steps.Retention {
		deleteStartedAt := time.Now()
		if err := db.DeleteOldLogs(ctx, database, settings.LogRetentionDays); err != nil {
			if errors.Is(err, context.Canceled) {
				slog.Info("log retention stopped for shutdown")
				return
			}
			cleanupSucceeded = false
			slog.Error("deleting old logs failed", "error", err)
		}
		// 快照元数据由多条日志共用，要等最后一条引用它的日志删掉，才能删它。
		if _, err := db.CollectLogMetas(ctx, database); err != nil {
			if errors.Is(err, context.Canceled) {
				slog.Info("log metadata collection stopped for shutdown")
				return
			}
			cleanupSucceeded = false
			slog.Error("collecting log metadata failed", "error", err)
		}
		if time.Since(deleteStartedAt) >= slowDBOperationThreshold {
			metrics.RecordSlowDBOperation()
		}
	}

	// 放在清正文和保留期清理之后，这样它们刚丢掉的正文都能算进来。
	if steps.Chunks {
		collectStartedAt := time.Now()
		collected, err := db.CollectLogChunks(ctx, database)
		switch {
		case errors.Is(err, context.Canceled):
			slog.Info("log chunk collection stopped for shutdown")
			return
		case err != nil:
			cleanupSucceeded = false
			slog.Error("collecting log body chunks failed", "error", err)
		case collected > 0:
			slog.Debug("collected log body chunks no log lists", "chunks", collected)
		}
		if time.Since(collectStartedAt) >= slowDBOperationThreshold {
			metrics.RecordSlowDBOperation()
		}
	}

	reclaimStartedAt := time.Now()
	pagesReclaimed, err := db.ReclaimFreePages(ctx, database, incrementalVacuumMaxPages)
	switch {
	case err != nil:
		cleanupSucceeded = false
		slog.Error("incremental SQLite vacuum failed", "error", err)
	case pagesReclaimed > 0:
		slog.Debug("reclaimed SQLite pages after log cleanup", "pages_reclaimed", pagesReclaimed)
	}
	if time.Since(reclaimStartedAt) >= slowDBOperationThreshold {
		metrics.RecordSlowDBOperation()
	}

	metrics.FinishCleanup(cleanupSucceeded, time.Since(cleanupStartedAt))
}
