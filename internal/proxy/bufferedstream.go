package proxy

import (
	"bytes"
	"context"
	"sync"
)

// bufferedStream 把非流式响应传给下游，等处理函数用完再写它的日志。
//
// 以前一读完上游响应体就写日志，那时客户端还一个字节都没收到。客户端在传送途中
// 离开，日志记的却是上游的应答：没人收到的请求记成 200，而流式路径把同样的情况
// 记成 499。在控制台筛选客户端断开，只能看到其中一半；看到哪一半，取决于模型
// 碰巧用没用流式。
//
// 推迟到 Close 再写，SSE 路径早已如此，原因相同。
type bufferedStream struct {
	body       *bytes.Reader
	requestCtx context.Context
	deps       Deps
	// upstreamStatus 是渠道返回的状态码；响应送达时客户端还在，日志就记它。
	upstreamStatus int32

	// mu 保护 entry，让多次关闭的响应体只记一次日志，例如重试先丢弃它、处理函数
	// 写完后又关闭它。
	mu    sync.Mutex
	entry *LogEntry
}

func newBufferedStream(requestCtx context.Context, body []byte, entry LogEntry,
	deps Deps, upstreamStatus int32) *bufferedStream {
	return &bufferedStream{
		body:           bytes.NewReader(body),
		requestCtx:     requestCtx,
		deps:           deps,
		upstreamStatus: upstreamStatus,
		entry:          &entry,
	}
}

// markRetried 标记这个响应已由另一次尝试取代。
func (s *bufferedStream) markRetried() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entry != nil {
		s.entry.Retried = true
	}
}

func (s *bufferedStream) Read(buffer []byte) (int, error) {
	return s.body.Read(buffer)
}

// Close 写日志，请求由哪一方结束，结果就归到哪一方。
func (s *bufferedStream) Close() error {
	s.mu.Lock()
	entry := s.entry
	s.entry = nil
	s.mu.Unlock()

	if entry == nil {
		return nil
	}

	// 已由重试取代的尝试保留上游的应答：客户端可能在那之后离开了，但这一行记
	// 的是渠道做了什么，不是送达情况。
	if !entry.Retried && s.requestCtx.Err() != nil {
		clientGone := int32(499)
		entry.StatusCode = &clientGone
		entry.Error = ptrTo("client disconnected before the response was delivered")
	}
	s.deps.LogWriter.Schedule(*entry)
	return nil
}
