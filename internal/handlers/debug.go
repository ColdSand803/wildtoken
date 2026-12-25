package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/liguangsheng/wildtoken/internal/apperr"
	"github.com/liguangsheng/wildtoken/internal/appstate"
	"github.com/liguangsheng/wildtoken/internal/db"
	"github.com/liguangsheng/wildtoken/internal/models"
)

// debugProtocolPaths 把协议映射到请求要发往的接口。
var debugProtocolPaths = map[string]string{
	"responses":        "responses",
	"chat_completions": "chat/completions",
	"messages":         "messages",
	// 图像生成没有参考客户端，只带普通的 JSON 请求头，也就是 protocolHeaders 给
	// 未知协议的那一份。
	"images": "images/generations",
}

// AdminDebugUpstream 把手工编辑的请求经一个渠道发出，答复边到边传回来。
//
// 不管上游是不是流式，这里的答复始终是事件流：页面只需要一条处理路径，非流式
// 答复不过是一个数据块就到齐了。事件依次为：
//
//	request   {url, headers, body}        发出的内容，凭证已脱敏
//	response  {status_code, headers, ttfb_ms}
//	chunk     {text, elapsed_ms}          零个或多个
//	done      {elapsed_ms}
//	error     {message, elapsed_ms}       传输失败时代替 done
//
// 所有时间都在这里测，从向上游发起请求的那一刻算起，页面上的三个数字因此用的是
// 同一个时钟。和模型测试一样，它会产生费用，也会记日志。
func AdminDebugUpstream(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := pathID(r)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		var input models.DebugRequest
		if err := decodeStrictJSON(w, r, &input); err != nil {
			apperr.WriteError(w, err)
			return
		}
		if err := input.Validate(); err != nil {
			apperr.WriteError(w, apperr.BadRequest(err.Error()))
			return
		}

		row, found, err := db.GetUpstream(r.Context(), state.DB, id)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		if !found {
			apperr.WriteError(w, apperr.NotFound("upstream not found"))
			return
		}

		overrides, err := parseExtraHeaders(row.ExtraHeaders)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		if err := validateOverrides(overrides); err != nil {
			apperr.WriteError(w, err)
			return
		}

		flusher, canFlush := w.(http.Flusher)
		if !canFlush {
			apperr.WriteError(w, apperr.Internal("streaming is not supported"))
			return
		}

		model := strings.TrimSpace(input.Model)
		if model == "" {
			model = bodyModel(input.Body)
		}

		// 查询参数和模型测试相同：Claude Code CLI 每次调用 /v1/messages 都会
		// 带上它。
		targetQuery := ""
		if input.Protocol == "messages" {
			targetQuery = "beta=true"
		}
		targetURL := buildProbeURL(row.BaseURL, debugProtocolPaths[input.Protocol], targetQuery)
		credential, err := probeKey(r.Context(), state.DB, &row, 0)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		headers := buildProtocolRequestHeaders(input.Protocol, model, credential.apiKey, overrides)

		w.Header().Set("content-type", "text/event-stream")
		w.Header().Set("cache-control", "no-store")
		w.WriteHeader(http.StatusOK)

		send := func(event string, payload any) {
			encoded, err := json.Marshal(payload)
			if err != nil {
				return
			}
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, encoded)
			flusher.Flush()
		}

		send("request", map[string]any{
			"url": targetURL, "headers": redactHeaderPreview(headers), "body": input.Body,
		})

		var splitter runeSplitter
		startedAt := time.Now()
		var logModel *string
		if model != "" {
			logModel = &model
		}
		_, err = sendAndLogProbe(r.Context(), state, consoleProbe{
			clientType:   probeModelTest,
			method:       http.MethodPost,
			url:          targetURL,
			headers:      headers,
			body:         input.Body,
			upstreamID:   &row.ID,
			upstreamName: &row.Name,
			keyID:        credential.keyID,
			keyName:      credential.keyName,
			model:        logModel,
			onResponse: func(status int, headers map[string]string) {
				send("response", map[string]any{
					"status_code": status,
					"headers":     redactModelTestResponseHeaders(headers),
					"ttfb_ms":     time.Since(startedAt).Milliseconds(),
				})
			},
			onChunk: func(chunk []byte) {
				if text := splitter.push(chunk); text != "" {
					send("chunk", map[string]any{"text": text, "elapsed_ms": time.Since(startedAt).Milliseconds()})
				}
			},
		}, probeTimeout(state, row.TimeoutSeconds))
		if rest := splitter.flush(); rest != "" {
			send("chunk", map[string]any{"text": rest, "elapsed_ms": time.Since(startedAt).Milliseconds()})
		}
		if err != nil {
			send("error", map[string]any{"message": err.Error(), "elapsed_ms": time.Since(startedAt).Milliseconds()})
			return
		}
		send("done", map[string]any{"elapsed_ms": time.Since(startedAt).Milliseconds()})
	}
}

// bodyModel 读取请求体的 model 字段，没有则返回 ""。
func bodyModel(body json.RawMessage) string {
	var fields struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &fields); err != nil {
		return ""
	}
	return strings.TrimSpace(fields.Model)
}

// runeSplitter 把字节流切成字符串，不会把一个字符切成两半。
//
// 每次读到哪里由网络决定，常常停在多字节字符的中间。把半个字符编码成 JSON，切口
// 两边都会变成 U+FFFD，所以不完整的尾部留给下一个数据块。
type runeSplitter struct {
	pending []byte
}

func (s *runeSplitter) push(chunk []byte) string {
	data := append(s.pending, chunk...)

	// 一个 UTF-8 字符最多 4 字节，所以没收全的字符只可能落在最后 3 个字节里。
	// 找到最后一个字符的开头，看它是否完整。
	cut := len(data)
	for back := 1; back <= 3 && back <= len(data); back++ {
		index := len(data) - back
		if utf8.RuneStart(data[index]) {
			if !utf8.FullRune(data[index:]) {
				cut = index
			}
			break
		}
	}

	s.pending = append([]byte(nil), data[cut:]...)
	return string(data[:cut])
}

// flush 返回还留着的部分。始终没凑成一个字符的字节原样发出，后面已经没有可
// 等的了。
func (s *runeSplitter) flush() string {
	rest := string(s.pending)
	s.pending = nil
	return rest
}
