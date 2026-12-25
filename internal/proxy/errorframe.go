package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"

	"github.com/liguangsheng/wildtoken/internal/models"
)

// bareErrorMaxBytes 是裸 JSON 还不完整时最多扣住的字节数。错误远用不到这么多。
const bareErrorMaxBytes = 64 << 10

// errorFramer 透传流，把上游以裸 JSON 写出的错误换成该路径所属协议的错误事件。
//
// 靠注释行保活的中转，失败时早已发出 200。有些中转就把原本随 502 返回的响应体
// 写进流里，new-api 改用事件格式之前就是这样：
//
//	: PING
//
//	{"error":{"message":"do request failed","type":"new_api_error","code":"do_request_failed"}}
//
// SSE 解析器都读不到这一行。客户端看到的是流中途断开，就重发同一个请求，连因为
// 太长而遭拒的也重发；日志则把最后一次这样的尝试记成 200。
type errorFramer struct {
	io.ReadCloser
	path        string
	observation *sseObservation

	// midLine 表示最后读到的字节还没到行尾。
	midLine bool
	// bare 是从以花括号开头的那一行起收到的内容，SSE 里没有这样的行。对它作出
	// 判定后 settled 置位，之后的内容直接透传。
	bare    []byte
	settled bool

	// ready 在继续读之前先交出；err 是那次读取的结束状态，在 ready 之后交出。
	ready []byte
	err   error
}

func (f *errorFramer) Read(buffer []byte) (int, error) {
	if len(f.ready) > 0 {
		read := copy(buffer, f.ready)
		f.ready = f.ready[read:]
		return read, nil
	}
	if f.err != nil {
		return 0, f.err
	}

	read, err := f.ReadCloser.Read(buffer)
	if f.settled {
		return read, err
	}
	passed := 0
	if f.bare == nil {
		if passed = f.bareStart(buffer[:read]); passed < 0 {
			return read, err
		}
	}
	// 暂时返回零字节是允许的，调用方的计时因此跟着上游走，而不是跟着这里的循环走。
	f.bare = append(f.bare, buffer[passed:read]...)
	f.err = err
	f.settle(err != nil)
	return passed, nil
}

// bareStart 查找第一个以花括号开头的行，没有时返回 -1。
func (f *errorFramer) bareStart(chunk []byte) int {
	for start := 0; start < len(chunk); {
		if !f.midLine && chunk[start] == '{' {
			return start
		}
		end := bytes.IndexByte(chunk[start:], '\n')
		f.midLine = end < 0
		if f.midLine {
			break
		}
		start += end + 1
	}
	return -1
}

// settle 在裸 JSON 已经完整、长到不可能是错误，或不会再有后续数据时，对它作出
// 判定。不是错误的原样交出。
func (f *errorFramer) settle(ended bool) {
	decoder := json.NewDecoder(bytes.NewReader(f.bare))
	var body jsonValue
	err := decoder.Decode(&body)
	if errors.Is(err, io.ErrUnexpectedEOF) && !ended && len(f.bare) < bareErrorMaxBytes {
		return
	}

	f.settled = true
	f.ready, f.bare = f.bare, nil
	if err != nil {
		return
	}
	if event := f.frame(body); event != nil {
		f.ready = append(event, f.ready[decoder.InputOffset():]...)
	}
}

// requestErrorTypes 是 Anthropic 和 OpenAI 文档中表示请求本身或其所属账号遭拒的
// 错误类型，重发结果也一样。
var requestErrorTypes = map[string]bool{
	"invalid_request_error": true,
	"request_too_large":     true,
	"authentication_error":  true,
	"permission_error":      true,
	"not_found_error":       true,
	"billing_error":         true,
	"insufficient_quota":    true,
}

// serverErrorTypes 是这两家文档中表示它们自身故障的错误类型。
var serverErrorTypes = map[string]bool{
	"server_error":        true,
	"api_error":           true,
	"overloaded_error":    true,
	"timeout_error":       true,
	"rate_limit_error":    true,
	"rate_limit_exceeded": true,
}

// frame 把错误响应体转成该路径所属协议的事件；响应体里没有错误，或这里不知道该
// 协议的错误事件时，返回 nil。
//
// 包成事件后状态码就丢了。同一个故障，表现为断线时客户端会重试；换成事件后
// 只听到一句 "no answer"，客户端就放弃了。所以只要不是请求本身的错，就在错误里
// 写明是谁的故障：说明用本网关的措辞，Pi 会据此重试；类型是中转自己定义的，就
// 换成协议里的类型，从 code 仍能看出原来是什么错误。
func (f *errorFramer) frame(body jsonValue) []byte {
	details := objectAt(body, "error")
	if message, ok := body["error"].(string); ok {
		details = jsonValue{"message": message}
	}
	if details == nil {
		return nil
	}

	name, serverError, payload := "", "server_error", jsonValue{"error": details}
	switch {
	case models.IsAnthropicMessages(f.path):
		name, serverError = "error", "api_error"
	case f.path == "responses":
		name = "error"
	case f.path != "chat/completions" && f.path != "completions":
		return nil
	}

	if kind, _ := details["type"].(string); !requestErrorTypes[kind] {
		if !serverErrorTypes[kind] {
			if code := details["code"]; code == nil || code == "" {
				details["code"] = kind
			}
			details["type"] = serverError
		}
		reason := upstreamRequestFailed
		if message, _ := details["message"].(string); message != "" {
			reason += ": " + message
		}
		details["message"] = reason
		f.observation.upstreamFault = true
	}

	if name != "" {
		payload["type"] = name
	}
	if f.path == "responses" {
		// OpenAI 的文档把这几个字段放在顶层，实际发送时却是嵌套的；客户端可能读
		// 其中任何一处。
		for _, field := range []string{"code", "message", "param"} {
			payload[field] = details[field]
		}
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return nil
	}
	event := "data: " + string(data) + "\n\n"
	if name != "" {
		event = "event: " + name + "\n" + event
	}
	return []byte(event)
}
