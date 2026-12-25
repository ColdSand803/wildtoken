package proxy

import (
	"context"
	"io"
	"sync"
	"time"

	"github.com/liguangsheng/wildtoken/internal/logbody"
)

// sseStream 把上游的 SSE 正文转发给下游，边转边观察；流不论因为什么结束，都会写
// 请求日志。
//
// Rust 实现靠 Drop 记录客户端断开。Go 没有析构函数，同样的保证来自 HTTP 服务器
// 总会关闭响应体：中途放弃的流由 Close 收尾。
type sseStream struct {
	upstream io.ReadCloser
	// requestCtx 是下游请求的 context，靠它区分是客户端走了，还是上游出错。
	requestCtx  context.Context
	attempt     *attemptTimeout
	capture     *responseCapture
	observation *sseObservation
	start       time.Time

	upstreamStatus    int
	responseHeaders   map[string]string
	logBodyMaxBytes   int
	deps              Deps
	policy            AutoWeightPolicy
	autoWeightEnabled bool
	upstreamID        int64

	// mu 保护 entry，谁先走到流的终点就由谁写日志：终止事件、其后的 EOF、读取
	// 失败，或者 Close。
	//
	// 它只保护 entry。其他字段都由读循环写入，再在 Close 里读取；两者都在
	// 处理函数自己的 goroutine 里运行，所以安全。要是从别的 goroutine 关闭正文，
	// 这把锁管不到的字段就会出现竞态。
	mu    sync.Mutex
	entry *LogEntry

	// requestBody 是发给上游的正文。流在用量到来之前就被放弃时，用它估算输入用量。
	requestBody replayBody

	// held 是 prime 预读的内容，先于其他数据交给调用方；heldErr 记下预读是怎么
	// 结束的，held 取完后返回它。
	held             []byte
	heldErr          error
	rememberResponse func(string) error
	rememberedID     string
}

// primeHoldBytes 限制流在等内容时最多扣住多少字节。超过就放行：这么大的数据不会
// 只是开头的铺垫。
const primeHoldBytes = 1 << 20

func newSSEStream(requestCtx context.Context, upstream io.ReadCloser, attempt *attemptTimeout,
	start time.Time, status int,
	responseHeaders map[string]string, logBodyMaxBytes, captureBytes int, entry LogEntry,
	deps Deps, policy AutoWeightPolicy, autoWeightEnabled bool, upstreamID int64,
	requestBody replayBody) *sseStream {
	deps.Metrics.StartSSEStream()
	observation := &sseObservation{}
	return &sseStream{
		upstream:          &errorFramer{ReadCloser: upstream, path: entry.Path, observation: observation},
		requestCtx:        requestCtx,
		attempt:           attempt,
		capture:           newResponseCapture(captureBytes),
		observation:       observation,
		start:             start,
		upstreamStatus:    status,
		responseHeaders:   responseHeaders,
		logBodyMaxBytes:   logBodyMaxBytes,
		deps:              deps,
		policy:            policy,
		autoWeightEnabled: autoWeightEnabled,
		upstreamID:        upstreamID,
		entry:             &entry,
		requestBody:       requestBody,
	}
}

func (s *sseStream) Read(buffer []byte) (int, error) {
	// prime 预读的数据当时已经观察过，这里只是交出去。
	if len(s.held) > 0 {
		read := copy(buffer, s.held)
		s.held = s.held[read:]
		if len(s.held) == 0 {
			s.held = nil
			if s.observation.terminalEventSeen {
				s.finishComplete()
			}
		}
		return read, nil
	}
	if s.heldErr != nil {
		s.finishRead(s.heldErr)
		return 0, s.heldErr
	}

	// 只在等上游时计时，所以回答再长也不会因此切断，读取方再慢也不会。
	s.attempt.extend()
	read, err := s.upstream.Read(buffer)
	s.attempt.pause()
	if read > 0 {
		s.observeChunk(buffer[:read])
	}
	if err == io.EOF {
		s.observation.finish(s.measure)
	}
	if routeErr := s.remember(); routeErr != nil {
		return 0, routeErr
	}
	if s.observation.terminalEventSeen {
		s.finishComplete()
	}
	s.finishRead(err)
	return read, err
}

// finishRead 在流因这次读取而结束时写日志。
func (s *sseStream) finishRead(err error) {
	switch {
	case err == io.EOF:
		s.finishComplete()
	case err != nil:
		s.finishInterrupted(err)
	}
}

// prime 一直预读，直到流里出现第一个可见 token，读到的内容留给 Read。在那之前
// 流的内容都还没到客户端，失败了还能换别的渠道。每扣住一个数据块就调一次
// onHold，让调用方保住客户端的连接。
//
// 流在出内容之前就失败时返回 false：收到错误事件、渠道超时、上游断开。没有内容
// 但正常结束的流，或超过 primeHoldBytes 的流，照原样交付。
func (s *sseStream) prime(onHold func()) bool {
	buffer := make([]byte, 32<<10)
	for {
		s.attempt.extend()
		read, err := s.upstream.Read(buffer)
		s.attempt.pause()
		if read > 0 {
			chunk := buffer[:read]
			s.observeChunk(chunk)
			s.held = append(s.held, chunk...)
		}
		if err != nil {
			s.heldErr = err
			// 终止事件缺了结尾的空行，流也算结束了。
			s.observation.finish(s.measure)
		}
		if routeErr := s.remember(); routeErr != nil {
			s.held, s.heldErr = nil, routeErr
			return false
		}

		switch {
		case s.observation.firstTokenMs != nil:
			return true
		case s.observation.streamError != nil:
			return false
		case s.observation.terminalEventSeen:
			return true
		case err != nil:
			return false
		case len(s.held) > primeHoldBytes:
			return true
		}
		if read > 0 && onHold != nil {
			onHold()
		}
	}
}

// remember 赶在任何含响应 ID 的数据块到达客户端之前运行。
func (s *sseStream) remember() error {
	id := s.observation.responseID
	if s.rememberResponse == nil || id == "" || id == s.rememberedID {
		return nil
	}
	if err := s.rememberResponse(id); err != nil {
		s.finishLog(500, ptrTo("could not preserve response account: "+err.Error()))
		s.rememberResponse = nil
		return err
	}
	s.rememberedID = id
	return nil
}

// abandon 把出内容之前就失败的流记成由另一次尝试取代的尝试，并释放它。
func (s *sseStream) abandon() {
	s.mu.Lock()
	if s.entry != nil {
		s.entry.Retried = true
	}
	s.mu.Unlock()

	switch {
	case s.observation.streamError != nil:
		// 按它报告的错误记日志；怪渠道的，扣渠道的健康分。
		s.finishComplete()
	case s.heldErr != nil && s.heldErr != io.EOF:
		// 渠道超时记 504，连接断开记 502。
		s.finishInterrupted(s.heldErr)
	default:
		if s.finishLog(502, ptrTo("upstream ended the stream before any content")) {
			s.deps.AutoWeight.RecordFailure(s.upstreamID, s.autoWeightEnabled, s.policy)
			s.deps.Metrics.RecordSSEUpstreamError()
		}
	}
	s.Close()
}

// Close 给客户端中途放弃的流收尾。
func (s *sseStream) Close() error {
	s.mu.Lock()
	pending := s.entry != nil
	s.mu.Unlock()

	if pending {
		// 除了最后一次读取之后的事件，其余都已交付：写日志之前，先读出这些事件
		// 里的用量。只差结尾空行的终止事件算已经到达，由 finish 确认。
		drained := false
		if !s.observation.terminalEventSeen && !s.observation.terminalEventPending {
			s.drain()
			drained = true
		}
		s.observation.finish(s.measure)
		if s.observation.terminalEventSeen && !drained {
			s.finishComplete()
		} else if s.finishLog(499,
			ptrTo("client disconnected before the SSE response completed")) {
			s.deps.Metrics.RecordSSEClientDisconnect()
		}
	}

	s.deps.Metrics.FinishSSEStream()
	err := s.upstream.Close()
	s.attempt.stop()
	return err
}

// drain 继续读中途放弃的流，直到终止事件，最多读 drainGrace。用量排在最后：
// 客户端读完最后一段内容就停下的话，不管是不是有意，都赶不上用量，日志里就没有
// 它，请求也从没计费。
func (s *sseStream) drain() {
	deadline := time.AfterFunc(drainGrace, s.attempt.cancel)
	defer deadline.Stop()

	buffer := make([]byte, 32<<10)
	for !s.observation.terminalEventSeen {
		s.attempt.extend()
		read, err := s.upstream.Read(buffer)
		s.attempt.pause()
		if read > 0 {
			s.observeChunk(buffer[:read])
		}
		if err != nil {
			return
		}
	}
}

func (s *sseStream) measure() int32 {
	return int32(time.Since(s.start).Milliseconds())
}

func (s *sseStream) observeChunk(chunk []byte) {
	s.capture.push(chunk)
	s.observation.observeChunk(chunk, s.measure)
	if s.observation.finalUsageSeen {
		s.requestBody = replayBody{}
	}
}

// recordResponseHealth 给走到终点的流加健康分。
//
// 只有 2xx 响应才会建流，所以走到终点一定是成功。这里不再检查状态码：检查会让人
// 以为这个类型可能带着失败的状态码，其实不会，还留下一个看着有覆盖、实际走
// 不到的分支。
func (s *sseStream) recordResponseHealth() {
	s.deps.AutoWeight.RecordSuccess(s.upstreamID, s.autoWeightEnabled, s.policy)
}

// finishComplete 给走到终点的流写日志。
//
// 健康分和日志共用同一道防重判断，因为一个流会不止一次走到这里：终止事件让它
// 结束，随后的 EOF 又来一次。在判断之外记分，同一个流会记两次，受罚的渠道就以
// 设定的两倍速度恢复。
//
// 以错误事件结束的流是失败的，虽然开头是 200。按 200 记日志，日志筛选和看板都
// 看不到这次失败，渠道反而加了分。
func (s *sseStream) finishComplete() {
	s.observation.finish(s.measure)
	if failure := s.observation.streamError; failure != nil {
		if s.finishLog(502, failure) {
			if s.observation.streamErrorFault {
				s.deps.AutoWeight.RecordFailure(s.upstreamID, s.autoWeightEnabled, s.policy)
			}
			s.deps.Metrics.RecordSSEUpstreamError()
		}
		return
	}

	if s.finishLog(int32(s.upstreamStatus), nil) {
		s.recordResponseHealth()
		s.deps.Metrics.RecordSSEComplete()
	}
}

// finishInterrupted 给在终止事件之前停下的流写日志，并归到真正中断它的那一方。
//
// 客户端走掉会取消请求的 context，读取随之失败，这种取消和上游引起的分不出来。
// 把这种失败全算到渠道头上，用户看长回答时按一下 Esc 这样的正常使用，就能把健康
// 渠道的权重压到零、退出轮换，而断开连接的指标却一直是零。
func (s *sseStream) finishInterrupted(err error) {
	// 只有客户端中止不该由渠道负责。健康分和日志一样，由 finishLog 的防重判断
	// 把关：已经在终止事件上结束的流，随后的读取仍可能失败；在判断之外记分，就
	// 会为一个日志已记成功的流扣渠道的分。
	message := err.Error()
	switch {
	case s.attempt.Expired():
		// 上游没有动静的时间超过了渠道允许的上限。
		if s.finishLog(504, &message) {
			s.deps.AutoWeight.RecordFailure(s.upstreamID, s.autoWeightEnabled, s.policy)
			s.deps.Metrics.RecordSSEUpstreamError()
		}
	case s.requestCtx.Err() != nil:
		if s.finishLog(499,
			ptrTo("client disconnected before the SSE response completed")) {
			s.deps.Metrics.RecordSSEClientDisconnect()
		}
	default:
		if s.finishLog(502, &message) {
			s.deps.AutoWeight.RecordFailure(s.upstreamID, s.autoWeightEnabled, s.policy)
			s.deps.Metrics.RecordSSEUpstreamError()
		}
	}
}

// finishLog 只写一次请求日志，别的路径已经记过这个流时返回 false。
//
// snapshotResponse 生成写进日志的响应。图片流会整个捕获，好把图片存成文件；日志
// 正文的上限只作用于剩下的部分。捕获超出上限的照旧记录，因为截断的事件解不了码。
func (s *sseStream) snapshotResponse() *logbody.Snapshot {
	body, byteLength := s.capture.bytes, s.capture.byteLength
	if byteLength == len(body) {
		body = s.deps.Images.Rewrite(body)
		byteLength = len(body)
	}
	return SnapshotResponseWithBodyLength(s.upstreamStatus, s.responseHeaders,
		body, byteLength, s.logBodyMaxBytes)
}

func (s *sseStream) finishLog(statusCode int32, streamError *string) bool {
	s.mu.Lock()
	entry := s.entry
	s.entry = nil
	s.mu.Unlock()

	if entry == nil {
		return false
	}

	s.observation.finish(s.measure)
	usage := s.observation.tokenUsage()
	// 客户端在上游给出最终用量之前放弃的流，按估算计费。上游照样会为输入和已经
	// 生成的内容向管理员收费；日志要是不记用量，赶在用量到来之前停下，就能花掉
	// 额度却不计数。
	if statusCode == 499 && !s.observation.finalUsageSeen {
		usage = s.estimateUsage(usage)
		message := "usage estimated"
		if streamError != nil {
			message = *streamError + "; " + message
		}
		streamError = &message
	}
	s.requestBody = replayBody{}
	responseSnapshot := s.snapshotResponse()

	entry.StatusCode = &statusCode
	entry.ResponseReasoningEffort = s.observation.responseReasoningEffort
	entry.PromptTokens = usage.PromptTokens
	entry.CompletionTokens = usage.CompletionTokens
	entry.TotalTokens = usage.TotalTokens
	entry.PromptCachedTokens = usage.PromptCachedTokens
	entry.CacheCreationTokens = usage.CacheCreationTokens
	entry.CompletionReasoningTokens = usage.CompletionReasoningTokens
	entry.FirstTokenMs = s.observation.firstTokenMs
	entry.DurationMs = elapsedMs(s.start)
	entry.Error = streamError
	entry.UpstreamResponse = responseSnapshot
	entry.DownstreamResponse = responseSnapshot

	s.deps.LogWriter.Schedule(*entry)
	return true
}

func ptrTo[T any](value T) *T { return &value }

// estimateUsage 补上中途放弃的流没报告的用量：message_start 没给输入，就从请求
// 估算；输出从已经流出的文本估算。Anthropic 的 message_start 会报 output_tokens
// 1 占位，所以报告的输出只有比估算值大时才采用。
func (s *sseStream) estimateUsage(reported TokenUsage) TokenUsage {
	prompt := reported.PromptTokens
	if prompt == nil {
		prompt = ptrTo(clampTokens(estimateRequestTokens(s.requestBody.bytes())))
	}
	completion := ptrTo(clampTokens(s.observation.outputEstimate))
	if reported.CompletionTokens != nil && *reported.CompletionTokens > *completion {
		completion = reported.CompletionTokens
	}

	estimated := reported
	estimated.PromptTokens = prompt
	estimated.CompletionTokens = completion
	estimated.TotalTokens = sumTokenParts(prompt, completion)
	return estimated
}
