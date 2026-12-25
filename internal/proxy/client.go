package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/liguangsheng/wildtoken/internal/apperr"
	"github.com/liguangsheng/wildtoken/internal/imagestore"
	"github.com/liguangsheng/wildtoken/internal/logbody"
	"github.com/liguangsheng/wildtoken/internal/metrics"
	"github.com/liguangsheng/wildtoken/internal/models"
)

// attemptTimeout 给一次上游尝试设时限，并记下尝试是不是因它而结束。
//
// 限制的是没有动静的时间，不是总时长。以前给整次尝试设截止时间，流式回答仅仅
// 因为长就会中断，而思考模型的回答恰恰就长。现在每到一个数据块就重新计时，真正
// 受限的只有「上游停止发送」。
//
// 知道计时有没有到点，才能区分网关超时和客户端离开：两者在读取端都表现为
// context 已取消。
type attemptTimeout struct {
	cancel  context.CancelFunc
	timer   *time.Timer
	window  time.Duration
	expired atomic.Bool
	// streaming 在开始转发流之后置位。此后客户端离开不会立即取消上游，而是再读
	// 最多 drainGrace，把用量读到。
	streaming atomic.Bool
	unfollow  func() bool
}

// drainGrace 是客户端离开后，为读到用量而继续读流的最长时间。用量紧跟最后一段
// 内容，几毫秒内就到；会因此截断的，只有没人在等的长回答。
const drainGrace = 2 * time.Second

// newAttemptTimeout 开始一次尝试，它的 context 由代码手动跟随客户端的 context。
// 以前直接派生，客户端一离开，上游读取就跟着取消，内容之后才到的用量来不及读，
// 这种中途丢弃的流从不计费。
func newAttemptTimeout(clientCtx context.Context, window time.Duration) (context.Context, *attemptTimeout) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(clientCtx))
	timeout := &attemptTimeout{cancel: cancel, window: window}
	timeout.timer = time.AfterFunc(window, func() {
		// 先记录，再取消：因取消而醒来的读取方总能看到原因。
		timeout.expired.Store(true)
		cancel()
	})
	timeout.unfollow = context.AfterFunc(clientCtx, func() {
		if timeout.streaming.Load() {
			time.AfterFunc(drainGrace, cancel)
			return
		}
		cancel()
	})
	return ctx, timeout
}

// extend 重新计时：这次尝试又在等上游了。
func (t *attemptTimeout) extend() { t.timer.Reset(t.window) }

// pause 在调用方忙于写下游时停止计时。客户端慢不等于上游没有动静；以前把两者混
// 为一谈，渠道会记上 504，还要扣健康分。
func (t *attemptTimeout) pause() { t.timer.Stop() }

// Expired 判断尝试是否因这个超时而结束。
func (t *attemptTimeout) Expired() bool { return t.expired.Load() }

// stop 释放计时器和这次尝试的 context。
func (t *attemptTimeout) stop() {
	t.unfollow()
	t.timer.Stop()
	t.cancel()
}

// IsChannelFault 判断失败的状态码是不是渠道自己的问题，是就立即扣它的健康分。
//
// 5xx、408 和 429 是：渠道宕机、太慢或已饱和。3xx 也是，推理接口不该这样应答。
// 其他 4xx 可能是请求本身的错，例如提示词长到哪个模型都装不下；以前这类也扣分，
// 几个坏请求就能让所有渠道退出路由。这类只有在另一个渠道成功处理同一请求之后，
// 调用方才扣分。
func IsChannelFault(status int) bool {
	return status < 400 || status >= 500 ||
		status == http.StatusRequestTimeout || status == http.StatusTooManyRequests
}

// BuildUpstreamURL 为代理路径拼出完整的上游 URL。
func BuildUpstreamURL(upstream *models.UpstreamRow, path, queryParams string) string {
	base := strings.TrimRight(upstream.BaseURL, "/")
	suffix := strings.TrimLeft(path, "/")

	// base 已以 /v1 结尾时，不再加第二个。
	target := base + "/v1/" + suffix
	if strings.HasSuffix(base, "/v1") {
		target = base + "/" + suffix
	}
	if queryParams != "" {
		target += "?" + queryParams
	}
	return target
}

// ExtractReasoningEffort 从 OpenAI 或 Anthropic 兼容的请求体中读取请求的
// 思考强度。
//
// 支持三个位置：顶层的 reasoning_effort（Chat Completions 和 o 系列）、嵌套的
// reasoning.effort（Responses API 风格）、嵌套的 output_config.effort
// （Anthropic Messages API 风格）。
func ExtractReasoningEffort(body []byte) *string {
	members, _, numbersFit, ok := scanObject(body)
	if !ok || !numbersFit {
		return nil
	}
	return reasoningEffort(body, members)
}

func mappedReasoningEffort(requestEffort *string, mappings map[string]string,
	preparedBody replayBody) *string {
	if requestEffort == nil {
		return nil
	}
	mapped, ok := mappings[strings.ToLower(*requestEffort)]
	if !ok {
		mapped, ok = mappings["*"]
	}
	if !ok || mapped == *requestEffort {
		return requestEffort
	}
	mapped = strings.TrimSpace(mapped)
	if mapped == "" {
		return ExtractReasoningEffort(preparedBody.bytes())
	}
	return &mapped
}

// EffortMappingsFromRow 解码渠道保存的思考强度映射。
//
// 空串和 "{}" 不解析，直接返回：每个代理请求都会走到这里，而几乎没有渠道配置映射。
func EffortMappingsFromRow(stored string) map[string]string {
	trimmed := strings.TrimSpace(stored)
	if trimmed == "" || trimmed == "{}" {
		return nil
	}
	var mappings map[string]string
	if err := json.Unmarshal([]byte(trimmed), &mappings); err != nil {
		return nil
	}
	return mappings
}

// effortEdits 对思考强度的三个位置应用映射：先找精确的键，没有就用 "*"。它还
// 判断调用方有没有给出强度；字段重复时逐个处理。
func effortEdits(body []byte, members []member, mappings map[string]string) ([]jsonEdit, bool) {
	if len(mappings) == 0 {
		return nil, false
	}

	var edits []jsonEdit
	specified := false
	rewrite := func(start, end int) {
		raw := body[start:end]
		value, ok := formatEffortJSON(raw)
		if !ok {
			// null 和空白字符串视为未设置，其他无效值原样转发。
			specified = specified || (raw[0] != '"' && string(raw) != "null")
			return
		}
		specified = true
		replacement, mapped := mappings[strings.ToLower(value)]
		if !mapped {
			replacement, mapped = mappings["*"]
		}
		if mapped && replacement != value {
			encoded, _ := json.Marshal(replacement)
			edits = append(edits, jsonEdit{start: start, end: end, text: encoded})
		}
	}
	for _, m := range members {
		switch m.name {
		case "reasoning_effort":
			rewrite(m.start, m.end)
		case "reasoning", "output_config":
			nested, _, _ := objectMembers(body[m.start:m.end])
			for _, n := range nested {
				if n.name == "effort" {
					rewrite(m.start+n.start, m.start+n.end)
				}
			}
		}
	}
	return edits, specified
}

func defaultEffortEdits(body []byte, members []member, closing int, path, effort string) []jsonEdit {
	encoded, _ := json.Marshal(effort)
	var parent string
	switch models.ProxyPath(path) {
	case "chat/completions":
		return setEffortMember(nil, 0, members, closing, "reasoning_effort", encoded)
	case "responses":
		parent = "reasoning"
	case "messages":
		parent = "output_config"
	default:
		return nil
	}

	object := `{"effort":` + string(encoded) + `}`
	var edits []jsonEdit
	for _, m := range members {
		if m.name != parent {
			continue
		}
		value := body[m.start:m.end]
		if string(value) == "null" {
			edits = append(edits, jsonEdit{start: m.start, end: m.end, text: []byte(object)})
			continue
		}
		nested, nestedClosing, ok := objectMembers(value)
		if !ok {
			return nil
		}
		edits = setEffortMember(edits, m.start, nested, nestedClosing, "effort", encoded)
	}
	if len(edits) == 0 {
		edits = append(edits, insertMember(0, members, closing, `"`+parent+`":`+object))
	}
	return edits
}

func setEffortMember(edits []jsonEdit, base int, members []member, closing int, name string, value []byte) []jsonEdit {
	before := len(edits)
	for _, m := range members {
		if m.name == name {
			edits = append(edits, jsonEdit{start: base + m.start, end: base + m.end, text: value})
		}
	}
	if len(edits) == before {
		edits = append(edits, insertMember(base, members, closing, `"`+name+`":`+string(value)))
	}
	return edits
}

// modelEdits 把每个 "model" 都改成转发用的模型名。必须全改，不能只改路由读到的
// 最后一个：字段重复时上游可能读第一个，不能让它拿到网关没检查过的模型。
func modelEdits(body []byte, members []member, forwardModel string) []jsonEdit {
	encoded, err := json.Marshal(forwardModel)
	if err != nil {
		return nil
	}

	var edits []jsonEdit
	for _, m := range members {
		if m.name != "model" {
			continue
		}
		var current string
		if json.Unmarshal(body[m.start:m.end], &current) != nil || current == forwardModel {
			continue
		}
		edits = append(edits, jsonEdit{start: m.start, end: m.end, text: encoded})
	}
	return edits
}

// usageEdits 为流式 Chat Completions 请求设置 stream_options.include_usage：
// 许多 OpenAI 兼容上游只有请求里明确要求，才在流里带用量，而网关要记录用量。
func usageEdits(body []byte, members []member, closing int) []jsonEdit {
	const options = `{"include_usage":true}`

	var edits []jsonEdit
	found := false
	for _, m := range members {
		if m.name != "stream_options" {
			continue
		}
		found = true

		value := body[m.start:m.end]
		nested, nestedClosing, ok := objectMembers(value)
		if !ok {
			// 不是对象的值（包括 null）直接替换，不做合并。
			edits = append(edits, jsonEdit{start: m.start, end: m.end, text: []byte(options)})
			continue
		}

		asked := false
		for _, n := range nested {
			if n.name != "include_usage" {
				continue
			}
			asked = true
			if string(value[n.start:n.end]) != "true" {
				edits = append(edits, jsonEdit{start: m.start + n.start, end: m.start + n.end,
					text: []byte("true")})
			}
		}
		if !asked {
			edits = append(edits, insertMember(m.start, nested, nestedClosing, `"include_usage":true`))
		}
	}
	if !found {
		edits = append(edits, insertMember(0, members, closing, `"stream_options":`+options))
	}
	return edits
}

// PrepareUpstreamBody 按选中的上游改写 JSON 请求体：转发用的模型名、渠道的
// 思考强度映射，以及流式 Chat Completions 所需的用量选项。其余字节按调用方发
// 来的原样送达上游。
//
// effortMappings 改写显式给出的强度，没给时可以补一个默认值。
func PrepareUpstreamBody(body []byte, forwardModel *string, path string,
	effortMappings map[string]string) []byte {
	members, closing, ok := objectMembers(body)
	if !ok {
		return body
	}
	edits, _ := requestEdits(body, members, closing, forwardModel, path, effortMappings)
	return applyEdits(body, edits)
}

func requestEdits(body []byte, members []member, closing int,
	forwardModel *string, path string, effortMappings map[string]string) ([]jsonEdit, *string) {
	edits, specified := effortEdits(body, members, effortMappings)
	var addedEffort *string
	if !specified {
		value := strings.TrimSpace(effortMappings["default"])
		if value == "" {
			value = strings.TrimSpace(effortMappings["*"])
		}
		if value != "" {
			edits = defaultEffortEdits(body, members, closing, path, value)
			if len(edits) != 0 {
				addedEffort = &value
			}
		}
	}
	if forwardModel != nil {
		edits = append(edits, modelEdits(body, members, *forwardModel)...)
	}
	if strings.Trim(path, "/") == "chat/completions" && requestsStreaming(body, members) {
		edits = append(edits, usageEdits(body, members, closing)...)
	}
	return edits, addedEffort
}

// requestsStreaming 按 json.Unmarshal 的规则读取 "stream"：重复时以最后一个为准。
func requestsStreaming(body []byte, members []member) bool {
	stream := false
	for _, m := range members {
		if m.name == "stream" {
			stream = string(body[m.start:m.end]) == "true"
		}
	}
	return stream
}

// PreparedRequest 是从一次尝试的请求得出的全部内容：URL、请求头、上游请求体，
// 以及它们的日志快照。
//
// 只计算一次，调用方兜底的中断日志和真正的上游调用共用，不必各自重做一遍 JSON
// 解析和截断。
type PreparedRequest struct {
	Path           string
	URL            string
	ForwardHeaders map[string]string
	upstreamBody   replayBody
	// ReasoningEffort 是调用方请求的强度。UpstreamReasoningEffort 是经过渠道的
	// 映射（精确的键、"*" 或 "default"）之后，实际发给上游的强度。
	ReasoningEffort         *string
	UpstreamReasoningEffort *string
	DownstreamSnapshot      *logbody.Snapshot
	UpstreamSnapshot        *logbody.Snapshot
}

// PrepareRequest 针对选中的上游准备好一次尝试。
func PrepareRequest(downstreamHeaders http.Header, upstream *models.UpstreamRow,
	method, path, queryParams string, forwardModel *string, body []byte,
	logBodyMaxBytes int) (*PreparedRequest, error) {
	target := "/v1/" + strings.TrimLeft(path, "/")
	if queryParams != "" {
		target += "?" + queryParams
	}
	return PrepareRequestWithDownstreamTarget(downstreamHeaders, upstream, method, target,
		path, queryParams, forwardModel, body, logBodyMaxBytes)
}

// PrepareRequestWithDownstreamTarget 准备上游请求，同时保留下游原始的请求目标，
// 供下游请求自己的快照使用。downstreamTarget 应为收到的 URL 的 RequestURI，此时
// 网关专用的查询参数还没去掉，所选上游的 base URL 也还没套用。
func PrepareRequestWithDownstreamTarget(downstreamHeaders http.Header, upstream *models.UpstreamRow,
	method, downstreamTarget, path, queryParams string, forwardModel *string, body []byte,
	logBodyMaxBytes int) (*PreparedRequest, error) {
	parsedBody, err := ParseRequestBody(downstreamHeaders, body)
	if err != nil {
		return nil, err
	}
	return PrepareRequestWithParsedBody(downstreamHeaders, upstream, method, downstreamTarget,
		path, queryParams, forwardModel, parsedBody, logBodyMaxBytes)
}

// PrepareRequestWithParsedBody 复用在 HTTP 入口解析出的请求元数据，包括改写上游
// 请求要用的成员原始偏移。
func PrepareRequestWithParsedBody(downstreamHeaders http.Header, upstream *models.UpstreamRow,
	method, downstreamTarget, path, queryParams string, forwardModel *string, body *RequestBody,
	logBodyMaxBytes int) (*PreparedRequest, error) {
	url := BuildUpstreamURL(upstream, path, queryParams)
	forwardHeaders, err := BuildForwardHeaders(downstreamHeaders, upstream, path)
	if err != nil {
		return nil, err
	}

	effortMappings := EffortMappingsFromRow(upstream.EffortMappings)
	upstreamBody, upstreamEffort, err := body.prepare(forwardModel, path, effortMappings)
	if err != nil {
		return nil, err
	}

	requestCapture, forwardedCapture := upstreamBody.capturePair(body.raw, logBodyMaxBytes)

	return &PreparedRequest{
		Path:                    path,
		URL:                     url,
		ForwardHeaders:          forwardHeaders,
		upstreamBody:            upstreamBody,
		ReasoningEffort:         body.ReasoningEffort(),
		UpstreamReasoningEffort: upstreamEffort,
		DownstreamSnapshot:      requestSnapshot(method, downstreamTarget, flattenHeaders(downstreamHeaders), requestCapture),
		UpstreamSnapshot:        requestSnapshot(method, url, forwardHeaders, forwardedCapture),
	}, nil
}

// Response 是代理得到的上游响应。Body 一定要关闭。
type Response struct {
	Status  int
	Headers map[string]string
	Body    io.ReadCloser
}

// Deps 是代理请求所需的共享服务。
type Deps struct {
	HTTPClient *http.Client
	AutoWeight *AutoWeightManager
	Metrics    *metrics.Runtime
	LogWriter  *LogWriter
	// Images 把生成的图片从日志正文移到文件里。为 nil 或已停用时，正文保持原样。
	Images         *imagestore.Store
	DefaultTimeout time.Duration
}

// IsImagePath 判断代理路径是否为图片接口（images/generations、images/edits
// 等），这些接口的响应带有 base64 图片。
func IsImagePath(path string) bool {
	return strings.HasPrefix(strings.TrimPrefix(path, "/v1/"), "images/") ||
		strings.HasPrefix(strings.TrimPrefix(path, "/"), "images/")
}

// RequestContext 标明一个代理请求的调用方和模型。
type RequestContext struct {
	DownstreamTokenID   int64
	DownstreamTokenName string
	// ClientIP 是调用方的地址，解析不出时为空。
	ClientIP   string
	ClientType string
	// DeclaredClient 是 X-Real-Client 里声明的客户端，没有声明时为空。
	DeclaredClient  string
	RequestModel    *string
	ForwardModel    *string
	Method          string
	Path            string
	LogBodyMaxBytes int
	// UpstreamKeyID 和 UpstreamKeyName 标明本次尝试所用的 Key；渠道靠自己的
	// 请求头鉴权时为 0 和 ""。
	UpstreamKeyID   int64
	UpstreamKeyName string
	// RequestID 写在本次尝试的日志行上，与同一下游请求的其他日志行关联。0 表示
	// 不设置。
	RequestID int64
	// RememberResponse 在响应 ID 到达调用方之前，先把对应的提供商状态持久化。
	RememberResponse func(string) error
	// HoldFailure 不为 nil 时，没得到应答的尝试把日志行交给它，不交给日志
	// 写入器；调用方等知道有没有另一次尝试取代它，再写这一行。为 nil 时立即写。
	HoldFailure func(LogEntry)
}

// logFailure 写入没得到应答的尝试的日志行；调用方要暂存时，交给调用方。
func (c RequestContext) logFailure(deps Deps, entry LogEntry) {
	if c.HoldFailure != nil {
		c.HoldFailure(entry)
		return
	}
	deps.LogWriter.Schedule(entry)
}

// Retry 释放一次失败的尝试，它已由另一次尝试取代。日志行现在就写，并标记为已
// 重试，不算作请求的最终结果。
func (r *Response) Retry() {
	switch stream := r.Body.(type) {
	case *sseStream:
		stream.abandon()
	case *bufferedStream:
		stream.markRetried()
		r.Body.Close()
	default:
		r.Body.Close()
	}
}

// Streaming 判断响应体是否为上游的事件流。
func (r *Response) Streaming() bool {
	_, ok := r.Body.(*sseStream)
	return ok
}

// Prime 先扣住流式响应，等里面出现内容才交出；在那之前失败，就能换到别的渠道，
// 客户端看不出来。每扣住一段数据调用一次 onHold。流在出现内容之前失败时，返回
// false。其他响应不用等，直接可用。
func (r *Response) Prime(onHold func()) bool {
	if stream, ok := r.Body.(*sseStream); ok {
		return stream.prime(onHold)
	}
	return true
}

// ProxyRequest 把请求转发给上游，SSE 响应体边到边传。
func ProxyRequest(ctx context.Context, deps Deps, policy AutoWeightPolicy,
	upstream *models.UpstreamRow, requestCtx RequestContext,
	prepared *PreparedRequest) (*Response, error) {
	start := time.Now()
	autoWeightEnabled := upstream.AutoWeightEnabled == 1

	timeout := deps.DefaultTimeout
	if upstream.TimeoutSeconds > 0 {
		timeout = time.Duration(upstream.TimeoutSeconds * float64(time.Second))
	}
	attemptCtx, attempt := newAttemptTimeout(ctx, timeout)

	request, replay, err := buildUpstreamRequest(attemptCtx, requestCtx.Method, prepared)
	if err != nil {
		attempt.stop()

		// 问题出在渠道自己的配置：用它的 base URL 构造不出请求。扣它的健康分，
		// 最终才能让它退出路由；不扣的话它一直保持满权重，往后的请求会再次选中
		// 它，以同样的方式失败。
		deps.AutoWeight.RecordFailure(upstream.ID, autoWeightEnabled, policy)

		// 在这里写日志，是因为调用方收到任何错误都会撤掉自己的兜底日志，认为
		// 这次尝试已经记过。以前唯独这条路径没记，请求完全没留下痕迹。
		message := err.Error()
		statusCode := int32(502)
		entry := baseLogEntry(requestCtx, upstream, prepared)
		entry.StatusCode = &statusCode
		entry.DurationMs = elapsedMs(start)
		entry.Error = &message
		requestCtx.logFailure(deps, entry)

		return nil, apperr.Upstream("the channel's base URL is invalid")
	}

	response, err := deps.HTTPClient.Do(request)
	if replay != nil {
		replay.body.Store(nil)
	}
	if err != nil {
		attempt.stop()

		// 客户端离开会取消这个请求，这里看到的失败和其他失败没有两样。这不是
		// 渠道造成的，所以记为客户端断开，不影响健康分。
		clientGone := !attempt.Expired() && ctx.Err() != nil

		statusCode := int32(502)
		switch {
		case clientGone:
			statusCode = 499
		case attempt.Expired():
			// 这次尝试自己的计时到点：网关超时。
			statusCode = 504
		}
		if !clientGone {
			deps.AutoWeight.RecordFailure(upstream.ID, autoWeightEnabled, policy)
		}

		message := err.Error()
		entry := baseLogEntry(requestCtx, upstream, prepared)
		entry.StatusCode = &statusCode
		entry.DurationMs = elapsedMs(start)
		entry.Error = &message
		requestCtx.logFailure(deps, entry)

		return nil, attemptFailure(statusCode)
	}

	responseHeaders := flattenHeaders(response.Header)
	contentType := responseHeaders["content-type"]
	declaredStream := IsSSEContentType(contentType)
	status := response.StatusCode

	if status >= 200 && status < 300 && declaredStream {
		entry := baseLogEntry(requestCtx, upstream, prepared)
		entry.Stream = true
		statusCode := int32(status)
		entry.StatusCode = &statusCode

		// 图片流完整保留，里面的图片才能保存；其他流只保留日志放得下的部分。
		captureBytes := requestCtx.LogBodyMaxBytes
		if deps.Images.Enabled() && IsImagePath(requestCtx.Path) {
			captureBytes = max(captureBytes, imagestore.MaxCaptureBytes)
		}
		stream := newSSEStream(ctx, response.Body, attempt, start, status, responseHeaders,
			requestCtx.LogBodyMaxBytes, captureBytes, entry, deps, policy, autoWeightEnabled, upstream.ID,
			prepared.upstreamBody)
		stream.rememberResponse = requestCtx.RememberResponse
		attempt.streaming.Store(true)
		return &Response{Status: status, Headers: responseHeaders, Body: stream}, nil
	}

	bodyBytes, observation, err := readResponseBody(response.Body, response.ContentLength,
		start, attempt.extend, declaredStream)
	response.Body.Close()
	attempt.stop()
	if err != nil {
		clientGone := !attempt.Expired() && ctx.Err() != nil

		statusCode := int32(502)
		switch {
		case clientGone:
			statusCode = 499
		case attempt.Expired():
			statusCode = 504
		}
		if !clientGone {
			deps.AutoWeight.RecordFailure(upstream.ID, autoWeightEnabled, policy)
		}

		message := err.Error()
		entry := baseLogEntry(requestCtx, upstream, prepared)
		entry.StatusCode = &statusCode
		entry.DurationMs = elapsedMs(start)
		entry.Error = &message
		requestCtx.logFailure(deps, entry)
		return nil, attemptFailure(statusCode)
	}

	// 2xx 的响应体如果是流，仍可能以错误事件结束。
	var streamError *string
	if status >= 200 && status < 300 {
		streamError = observation.streamError
	}

	switch {
	case streamError != nil:
		if observation.streamErrorFault {
			deps.AutoWeight.RecordFailure(upstream.ID, autoWeightEnabled, policy)
		}
	case status >= 200 && status < 300:
		deps.AutoWeight.RecordSuccess(upstream.ID, autoWeightEnabled, policy)
	case IsChannelFault(status):
		deps.AutoWeight.RecordFailure(upstream.ID, autoWeightEnabled, policy)
	}

	responseSnapshot := SnapshotResponse(status, responseHeaders, deps.Images.Rewrite(bodyBytes),
		requestCtx.LogBodyMaxBytes)
	isStream := declaredStream || bytes.HasPrefix(bodyBytes, []byte("data:"))
	// 以 text/plain 发来的流同样按流读取；以前当作 JSON 解析，用量为空，请求
	// 漏了计费。
	var usage TokenUsage
	var effort *string
	if isStream {
		usage = ExtractUsage(bodyBytes, "text/event-stream")
		effort = ExtractResponseReasoningEffort(bodyBytes, "text/event-stream")
	} else {
		usage, effort = summarizeJSONResponse(bodyBytes)
		if strings.Contains(strings.ToLower(contentType), "sse") {
			usage = ExtractUsage(bodyBytes, contentType)
		}
	}

	// 优先用流式读取时实测的首字耗时；事后从缓冲内容里检测只是兜底，而且只对流使用。
	var firstTokenMs *int32
	if isStream {
		firstTokenMs = observation.firstTokenMs
		if firstTokenMs == nil && HasVisibleToken(bodyBytes) {
			firstTokenMs = elapsedMs(start)
		}
	}

	entry := baseLogEntry(requestCtx, upstream, prepared)
	statusCode := int32(status)
	entry.StatusCode = &statusCode
	if streamError != nil {
		failed := int32(http.StatusBadGateway)
		entry.StatusCode = &failed
		entry.Error = streamError
	}
	entry.Stream = isStream
	entry.ResponseReasoningEffort = effort
	entry.PromptTokens = usage.PromptTokens
	entry.CompletionTokens = usage.CompletionTokens
	entry.TotalTokens = usage.TotalTokens
	entry.PromptCachedTokens = usage.PromptCachedTokens
	entry.CacheCreationTokens = usage.CacheCreationTokens
	entry.CompletionReasoningTokens = usage.CompletionReasoningTokens
	entry.FirstTokenMs = firstTokenMs
	entry.DurationMs = elapsedMs(start)
	entry.UpstreamResponse = responseSnapshot
	entry.DownstreamResponse = responseSnapshot

	if status >= 200 && status < 300 && requestCtx.RememberResponse != nil {
		id := responseID(bodyBytes)
		if id == "" {
			id = observation.responseID
		}
		if id != "" {
			if err := requestCtx.RememberResponse(id); err != nil {
				failed := int32(http.StatusInternalServerError)
				entry.StatusCode = &failed
				entry.Error = ptrTo("could not preserve response account: " + err.Error())
				requestCtx.logFailure(deps, entry)
				return nil, apperr.Internal("could not preserve response account")
			}
		}
	}

	// 日志在响应体关闭时才写，不在这里写。此时响应还完全没到客户端，现在就写，
	// 传送途中离开的客户端会记成已收到上游发来的内容。
	return &Response{
		Status:  status,
		Headers: responseHeaders,
		Body:    newBufferedStream(ctx, bodyBytes, entry, deps, statusCode),
	}, nil
}

// upstreamRequestFailed 是上游失败时给调用方的说明。
const upstreamRequestFailed = "the upstream request failed"

// attemptFailure 是尝试没得到应答时返回给调用方的错误。传输层的错误里有上游
// URL，连查询参数都在，那是给管理员在日志里看的；以前原样返回，持有令牌的人都能
// 看到。超时返回 504，与日志一致。
func attemptFailure(statusCode int32) error {
	if statusCode == http.StatusGatewayTimeout {
		return apperr.GatewayTimeout("the upstream did not respond in time")
	}
	return apperr.Upstream(upstreamRequestFailed)
}

func buildUpstreamRequest(ctx context.Context, method string, prepared *PreparedRequest) (*http.Request, *uploadReplay, error) {
	var body io.Reader
	var replay *uploadReplay
	sent := prepared.upstreamBody
	size := len(sent.data)
	if sent.parts != nil {
		size = sent.size
	}
	if sent.parts != nil || size >= segmentedBodyMinBytes {
		replay = &uploadReplay{}
		replay.body.Store(&sent)
		body, _ = replay.open()
	} else if len(sent.data) > 0 {
		body = bytes.NewReader(sent.data)
	}

	request, err := http.NewRequestWithContext(ctx, method, prepared.URL, body)
	if err != nil {
		return nil, nil, apperr.Upstream(err.Error())
	}
	if replay != nil {
		request.ContentLength = int64(size)
		request.GetBody = replay.open
	}
	for name, value := range prepared.ForwardHeaders {
		if containsFold(HopByHopHeaders, name) {
			continue
		}
		request.Header.Set(name, value)
	}
	return markRelayRequest(request, prepared.Path), replay, nil
}

// baseLogEntry 填写每次尝试都要记录的字段，与结果无关。
func baseLogEntry(requestCtx RequestContext, upstream *models.UpstreamRow,
	prepared *PreparedRequest) LogEntry {
	upstreamID := upstream.ID
	upstreamName := upstream.Name
	var tokenID *int64
	var tokenName *string
	if requestCtx.DownstreamTokenID > 0 {
		tokenID = &requestCtx.DownstreamTokenID
		tokenName = &requestCtx.DownstreamTokenName
	}
	clientType := requestCtx.ClientType

	// 用 nil 而不是指向 "" 的指针：这一列为空表示「未知」，空字符串会显示成空白
	// 单元格，而不是短横线。
	var clientIP *string
	if requestCtx.ClientIP != "" {
		address := requestCtx.ClientIP
		clientIP = &address
	}
	var declaredClient *string
	if requestCtx.DeclaredClient != "" {
		name := requestCtx.DeclaredClient
		declaredClient = &name
	}

	return LogEntry{
		Method:                  requestCtx.Method,
		Path:                    requestCtx.Path,
		DownstreamTokenID:       tokenID,
		DownstreamTokenName:     tokenName,
		ClientIP:                clientIP,
		ClientType:              &clientType,
		DeclaredClient:          declaredClient,
		UpstreamID:              &upstreamID,
		UpstreamName:            &upstreamName,
		UpstreamKeyID:           requestCtx.UpstreamKeyID,
		UpstreamKeyName:         requestCtx.UpstreamKeyName,
		RequestID:               requestCtx.RequestID,
		Model:                   requestCtx.ForwardModel,
		RequestModel:            requestCtx.RequestModel,
		UpstreamModel:           requestCtx.ForwardModel,
		ReasoningEffort:         prepared.ReasoningEffort,
		UpstreamReasoningEffort: prepared.UpstreamReasoningEffort,
		DownstreamRequest:       prepared.DownstreamSnapshot,
		UpstreamRequest:         prepared.UpstreamSnapshot,
	}
}

func elapsedMs(start time.Time) *int32 {
	measured := int32(time.Since(start).Milliseconds())
	return &measured
}

func flattenHeaders(headers http.Header) map[string]string {
	flattened := make(map[string]string, len(headers))
	for name, values := range headers {
		if len(values) > 0 {
			flattened[strings.ToLower(name)] = values[0]
		}
	}
	return flattened
}

// MaxUpstreamResponseBytes 是缓冲上游响应的大小上限。
//
// 下游请求体早有上限，响应却没有：异常或遭入侵的渠道返回的响应体，单个就可能大
// 到耗尽网关内存，几个并发更是直接就能耗尽。这个上限远高于任何真实的补全，只会
// 拦住没有正常应答的渠道。
const MaxUpstreamResponseBytes = 128 << 20

// ErrUpstreamResponseTooLarge 表示缓冲的响应超过了上限。
var ErrUpstreamResponseTooLarge = errors.New("upstream response exceeded the maximum buffered size")

// readResponseBody 读取完整的上游响应体，内容可能是 SSE 时，顺便检测首字耗时和
// 错误。普通 JSON 不必逐行扫描。size 是声明的长度，没有声明时为 -1：有声明的，
// 按这个大小一次分配缓冲区；声明超过上限的，不读就拒绝。
//
// 每到一个数据块调用一次 progress，尝试的计时因此只量上游没有动静的时间，而不是
// 长响应体传完的总时间。
func readResponseBody(body io.Reader, size int64, start time.Time,
	progress func(), declaredStream bool) ([]byte, *sseObservation, error) {
	if size > MaxUpstreamResponseBytes {
		return nil, nil, ErrUpstreamResponseTooLarge
	}
	var collected bytes.Buffer
	if size > 0 {
		collected.Grow(int(size))
	}
	observation := &sseObservation{}
	measure := func() int32 { return int32(time.Since(start).Milliseconds()) }
	probing, plainJSON := !declaredStream, false

	buffer := make([]byte, 32*1024)
	for {
		read, err := body.Read(buffer)
		if read > 0 {
			if collected.Len()+read > MaxUpstreamResponseBytes {
				return nil, nil, ErrUpstreamResponseTooLarge
			}
			progress()
			chunk := buffer[:read]
			collected.Write(chunk)
			if probing {
				if first := bytes.TrimLeft(chunk, " \t\r\n"); len(first) > 0 {
					probing = false
					plainJSON = first[0] == '{' || first[0] == '['
					chunk = collected.Bytes()
				}
			}
			if !probing && !plainJSON {
				observation.observeChunk(chunk, measure)
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, nil, err
		}
	}

	// 最后不完整的一行也要观察，与缓冲检测保持一致。
	observation.finish(measure)
	return collected.Bytes(), observation, nil
}
