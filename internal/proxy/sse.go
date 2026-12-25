package proxy

import (
	"bytes"
	"encoding/json"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxSSEEventBytes 限制缓冲的一行 SSE 最长多少字节，免得一直不换行的畸形流让
// 观察器无限增长。
const maxSSEEventBytes = 4 * 1024 * 1024

// TokenUsage 是响应报告的用量明细。
type TokenUsage struct {
	PromptTokens              *int32
	CompletionTokens          *int32
	TotalTokens               *int32
	PromptCachedTokens        *int32
	CacheCreationTokens       *int32
	CompletionReasoningTokens *int32
}

// jsonValue 是解码后的 JSON 文档，各提取函数按键逐层取值。
type jsonValue = map[string]any

func objectAt(value any, keys ...string) jsonValue {
	for _, key := range keys {
		object, ok := value.(jsonValue)
		if !ok {
			return nil
		}
		value = object[key]
	}
	object, _ := value.(jsonValue)
	return object
}

func valueAt(value any, keys ...string) any {
	for _, key := range keys {
		object, ok := value.(jsonValue)
		if !ok {
			return nil
		}
		value = object[key]
	}
	return value
}

func nonEmptyString(value any) bool {
	text, ok := value.(string)
	return ok && text != ""
}

func nonEmptyArray(value any) bool {
	items, ok := value.([]any)
	return ok && len(items) > 0
}

// jsonHasVisibleToken 判断解析后的 SSE 载荷是否带来第一个可见的生成 token。
//
// 文本增量算，第一个非空的工具调用增量也算：模型只流式输出函数调用、既没有内容
// 也没有思考文本时，常见的就是后一种。
func jsonHasVisibleToken(payload jsonValue) bool {
	// Anthropic Messages API 的流式事件。
	if eventType, _ := payload["type"].(string); eventType == "content_block_delta" ||
		eventType == "content_block_start" {
		delta := payload["delta"]
		if delta == nil {
			delta = payload["content_block"]
		}
		if nonEmptyString(valueAt(delta, "text")) ||
			nonEmptyString(valueAt(delta, "thinking")) ||
			nonEmptyString(valueAt(delta, "partial_json")) {
			return true
		}
	}

	if choices, ok := payload["choices"].([]any); ok {
		for _, choice := range choices {
			delta := valueAt(choice, "delta")
			if nonEmptyString(valueAt(delta, "content")) ||
				nonEmptyString(valueAt(delta, "reasoning_content")) ||
				nonEmptyString(valueAt(delta, "reasoning")) ||
				nonEmptyString(valueAt(delta, "text")) {
				return true
			}
			// 纯工具调用的流没有文本内容，所以第一个 tool_calls 数据块就算首个
			// token，否则 Agent 和工具调用的轮次在控制台里会是空白。
			if nonEmptyArray(valueAt(delta, "tool_calls")) {
				return true
			}
			if nonEmptyString(valueAt(choice, "text")) ||
				nonEmptyString(valueAt(choice, "message", "content")) {
				return true
			}
			if nonEmptyArray(valueAt(choice, "message", "tool_calls")) {
				return true
			}
		}
	}

	// OpenAI Responses API 的流式事件。
	switch eventType, _ := payload["type"].(string); eventType {
	case "response.output_text.delta", "response.reasoning_text.delta",
		"response.reasoning_summary_text.delta", "response.function_call_arguments.delta",
		"response.custom_tool_call_input.delta":
		delta := payload["delta"]
		if nonEmptyString(delta) {
			return true
		}
		if object, ok := delta.(jsonValue); ok && len(object) > 0 {
			return true
		}
	}

	return false
}

// forEachSSELine 按换行符逐行遍历缓冲好的正文，visit 返回 false 时提前停止。
//
// 每行都是正文的切片，不是拷贝。以前把正文转成字符串再切分，要多分配一整份拷贝，
// 外加每行一个切片头：一个字节都还没解析，就用掉正文几倍的内存；而且有三处各自
// 读取，同一份正文每处都要付一遍。渠道要是恶意返回大响应，占用的内存会放大到
// 响应大小的好几倍。
func forEachSSELine(body []byte, visit func(line []byte) bool) {
	for len(body) > 0 {
		line, rest, found := bytes.Cut(body, []byte("\n"))
		if !visit(line) {
			return
		}
		if !found {
			return
		}
		body = rest
	}
}

// sseDataBytes 返回 `data:` 行的载荷，是这一行的切片。
func sseDataBytes(line []byte) ([]byte, bool) {
	rest, found := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:"))
	if !found {
		return nil, false
	}
	return bytes.TrimLeft(rest, " \t"), true
}

// HasVisibleToken 判断缓冲的 SSE 数据块里有没有内容 token。
func HasVisibleToken(chunk []byte) bool {
	visible := false
	forEachSSELine(chunk, func(line []byte) bool {
		if sseBytesLineHasVisibleToken(line) {
			visible = true
			return false
		}
		return true
	})
	return visible
}

// usageInt32 读取数值型的用量字段，JSON 解码后它是 float64。
//
// 放不下的数值按缺失处理，不拿别的值顶替。超出范围或为 NaN 的浮点数做 int32()
// 转换，结果由实现决定，实际会得到一个很大的负数。额度计数器把它当成「没有
// 用量」跳过，等于白送 token。改成截到最大值更糟：一次错误的报告就会花光令牌的
// 全部额度并写进库，客户被挡在外面，直到管理员重置。
//
// 真实的请求不会花掉二十亿 token，这么大的值根本不是计数，如实的记法就是这个
// 请求的用量未知。
func usageInt32(value any) *int32 {
	number, ok := value.(float64)
	if !ok {
		return nil
	}
	// NaN 两个比较都不成立，按缺失处理。
	if !(number >= 0 && number <= float64(math.MaxInt32)) {
		return nil
	}
	converted := int32(number)
	return &converted
}

// firstUsageInt32 返回第一个有值的字段。
func firstUsageInt32(values ...any) *int32 {
	for _, value := range values {
		if converted := usageInt32(value); converted != nil {
			return converted
		}
	}
	return nil
}

// sumTokenParts 把有值的部分相加，一个都没有时返回 nil。
//
// 求和用 int64，因为上游给的三个计数可能各自都在范围内，加起来却溢出 int32；回
// 绕成负数的总和，额度计数器会当成「没有用量」。放不下的总和按缺失处理，理由和
// usageInt32 一样。
func sumTokenParts(parts ...*int32) *int32 {
	var sum int64
	any := false
	for _, part := range parts {
		if part != nil {
			any = true
			sum += int64(*part)
		}
	}
	if !any || sum > math.MaxInt32 {
		return nil
	}
	total := int32(sum)
	return &total
}

// isAnthropicStyleUsage 区分用量是 Anthropic Messages 的，还是 OpenAI Chat 和
// Responses 的。
//
// Anthropic：
//   - input_tokens 是剩余部分（只含未命中缓存的）；顶层的缓存字段要另外相加
//   - output_tokens 已包含思考；明细只是其中的拆分
//
// OpenAI 和 Codex：
//   - prompt_tokens/input_tokens 已包含缓存的 token
//   - completion_tokens/output_tokens 已包含思考
//   - 以嵌套的 *_details 和 total_tokens 为准；明细绝不再加一遍
func isAnthropicStyleUsage(usage jsonValue) bool {
	// prompt_tokens 是 OpenAI 的叫法，始终包含缓存。LiteLLM 会把它和 Anthropic
	// 的顶层缓存字段一起给出；当成 Anthropic 来读，缓存会多加一次，上游给的总数
	// 反而被忽略。
	if _, ok := usage["prompt_tokens"]; ok {
		return false
	}
	if _, ok := usage["cache_read_input_tokens"]; ok {
		return true
	}
	if _, ok := usage["cache_read_tokens"]; ok {
		return true
	}
	if valueAt(usage, "output_tokens_details", "thinking_tokens") != nil {
		return true
	}
	_, hasCacheCreation := usage["cache_creation_input_tokens"]
	_, hasTotal := usage["total_tokens"]
	return hasCacheCreation && !hasTotal
}

func extractUsageValues(usage jsonValue) TokenUsage {
	// OpenAI 报 prompt_tokens/completion_tokens；Responses、Codex 和 Anthropic
	// 报 input_tokens/output_tokens。
	rawPrompt := firstUsageInt32(usage["prompt_tokens"], usage["input_tokens"])
	rawCompletion := firstUsageInt32(usage["completion_tokens"], usage["output_tokens"])
	upstreamTotal := usageInt32(usage["total_tokens"])

	// Anthropic 的顶层缓存字段，要另外相加。OpenAI 嵌套的 cached_tokens 是
	// prompt/input 的子集，不能拿来重新累加。
	topLevelCacheRead := firstUsageInt32(
		usage["cache_read_input_tokens"], usage["cache_read_tokens"])
	topLevelCacheCreation := firstUsageInt32(
		usage["cache_creation_input_tokens"], usage["cache_creation_tokens"])

	// 缓存读取的明细，在 OpenAI 是子集，在 Anthropic 是顶层字段。
	promptCached := firstUsageInt32(
		valueAt(usage, "prompt_tokens_details", "cached_tokens"),
		valueAt(usage, "input_tokens_details", "cached_tokens"),
		usage["cache_read_input_tokens"],
		usage["cache_read_tokens"],
		valueAt(usage, "input_token_details", "cache_read"),
	)
	// 缓存写入的明细，在 Anthropic 是 creation 字段，在 OpenAI 是
	// cache_write_tokens。
	cacheCreation := firstUsageInt32(
		usage["cache_creation_input_tokens"],
		usage["cache_creation_tokens"],
		valueAt(usage, "prompt_tokens_details", "cache_write_tokens"),
		valueAt(usage, "input_tokens_details", "cache_write_tokens"),
		valueAt(usage, "input_tokens_details", "cache_creation_tokens"),
		valueAt(usage, "input_tokens_details", "cache_creation"),
		valueAt(usage, "input_token_details", "cache_creation"),
	)
	// 思考用量的明细单独给出，从不加进 completion_tokens。
	completionReasoning := firstUsageInt32(
		valueAt(usage, "completion_tokens_details", "reasoning_tokens"),
		valueAt(usage, "output_tokens_details", "reasoning_tokens"),
		valueAt(usage, "output_tokens_details", "thinking_tokens"),
		usage["thinking_tokens"],
	)

	anthropicStyle := isAnthropicStyleUsage(usage)

	prompt := rawPrompt
	if anthropicStyle {
		// Anthropic 的总输入是剩余输入加缓存写入再加缓存读取。
		if aggregated := sumTokenParts(rawPrompt, topLevelCacheCreation, topLevelCacheRead); aggregated != nil {
			prompt = aggregated
		}
	}
	// 两家的 output/completion 都是已含明细的计费总量。
	completion := rawCompletion

	var total *int32
	switch {
	case anthropicStyle:
		// Anthropic 没有 total_tokens，用累加后的输入加输出重新算。
		if prompt != nil && completion != nil {
			total = sumTokenParts(prompt, completion)
		} else if upstreamTotal != nil {
			total = upstreamTotal
		} else {
			total = sumTokenParts(prompt, completion)
		}
	case upstreamTotal != nil:
		// OpenAI 给了 total_tokens 就以它为准。
		total = upstreamTotal
	default:
		total = sumTokenParts(prompt, completion)
	}

	return TokenUsage{
		PromptTokens:              prompt,
		CompletionTokens:          completion,
		TotalTokens:               total,
		PromptCachedTokens:        promptCached,
		CacheCreationTokens:       cacheCreation,
		CompletionReasoningTokens: completionReasoning,
	}
}

// usageObject 找出载荷里的用量：在顶层、在 `response` 下（Responses API），或在
// `message` 下（Anthropic 的 message_start）。
func usageObject(payload jsonValue) jsonValue {
	for _, path := range [][]string{{"usage"}, {"response", "usage"}, {"message", "usage"}} {
		if usage := objectAt(payload, path...); usage != nil {
			return usage
		}
	}
	return nil
}

// usageFromValue 读取单个载荷里的用量。
func usageFromValue(payload jsonValue) (TokenUsage, bool) {
	usage := usageObject(payload)
	if usage == nil {
		return TokenUsage{}, false
	}
	return extractUsageValues(usage), true
}

// usageReport 把一个流在各个事件里报告的用量合并起来。
//
// Anthropic 分开报：message_start 带输入计数，message_delta 带输出，兼容上游
// 不一定在后者里重复前者。只留最后一次报告的话，这种流的输入 token 会全部丢掉，
// 日志里没有，令牌额度也没算。后面的报告又给出的字段以后面的为准，没给的保留
// 先前的值。
type usageReport struct {
	fields jsonValue
}

func (r *usageReport) add(payload jsonValue) {
	usage := usageObject(payload)
	if usage == nil {
		return
	}
	if r.fields == nil {
		r.fields = jsonValue{}
	}
	maps.Copy(r.fields, usage)
}

func (r *usageReport) usage() TokenUsage {
	if r.fields == nil {
		return TokenUsage{}
	}
	return extractUsageValues(r.fields)
}

// channelFaultStreamErrors 列出流内错误中该怪渠道、不怪请求的类型：过载、服务端
// 故障和限速。
var channelFaultStreamErrors = map[string]bool{
	"overloaded_error":    true,
	"api_error":           true,
	"rate_limit_error":    true,
	"server_error":        true,
	"rate_limit_exceeded": true,
	// 中转自己的并发上限，见过把连接挂住约 45 秒才报出来。
	"gateway_concurrency_limit": true,
}

// streamErrorFromValue 读出 `error` 或 `response.failed` 事件报告的失败，以及
// 是不是渠道的责任。
//
// 这种流开头是 200，失败只有在这里才看得到。Anthropic 把错误嵌在 `error` 下；
// Responses API 的 error 事件把字段放在顶层，响应失败时则放在 response.error
// 下。OpenAI 兼容上游直接发 {"error": {...}} 数据块，不带 type。
func streamErrorFromValue(payload jsonValue) (message string, channelFault, ok bool) {
	var details jsonValue
	switch payload["type"] {
	case "error":
		details = objectAt(payload, "error")
		if details == nil {
			details = payload
		}
	case "response.failed":
		details = objectAt(payload, "response", "error")
	case nil:
		if details = objectAt(payload, "error"); details == nil {
			return "", false, false
		}
	default:
		return "", false, false
	}

	// 给了 code 就用 code 当错误类型；Anthropic 嵌套的错误把类型写在自己的 type
	// 里，而顶层的 type 只会重复事件的类型。
	kind, _ := valueAt(details, "code").(string)
	if kind == "" {
		if nested, _ := valueAt(details, "type").(string); nested != "error" {
			kind = nested
		}
	}
	detail, _ := valueAt(details, "message").(string)

	message = "upstream reported an error in the stream"
	for _, part := range []string{kind, detail} {
		if part != "" {
			message += ": " + part
		}
	}
	return message, channelFaultStreamErrors[kind], true
}

func responseReasoningEffortFromValue(payload jsonValue) (string, bool) {
	scope := any(payload)
	if nested := objectAt(payload, "response"); nested != nil {
		scope = nested
	}
	effort, ok := valueAt(scope, "reasoning", "effort").(string)
	if !ok {
		return "", false
	}
	effort = strings.TrimSpace(effort)
	return effort, effort != ""
}

func summarizeJSONResponse(body []byte) (TokenUsage, *string) {
	payload, ok := decodeMembers(body, "usage", "response", "message", "reasoning")
	if !ok {
		return TokenUsage{}, nil
	}
	usage, _ := usageFromValue(payload)
	if effort, ok := responseReasoningEffortFromValue(payload); ok {
		return usage, &effort
	}
	return usage, nil
}

// ExtractUsage 从 SSE 流正文或 JSON 正文里读取 token 用量。
func ExtractUsage(rawBody []byte, contentType string) TokenUsage {
	if IsSSEContentType(contentType) || strings.Contains(strings.ToLower(contentType), "sse") {
		// 流会多次报告用量，有时拆在几个事件里。
		var report usageReport
		forEachSSELine(rawBody, func(line []byte) bool {
			data, ok := sseDataBytes(line)
			if !ok || string(data) == "[DONE]" {
				return true
			}
			var payload jsonValue
			if err := json.Unmarshal(data, &payload); err != nil {
				return true
			}
			report.add(payload)
			return true
		})
		return report.usage()
	}

	if payload, ok := decodeMembers(rawBody, "usage", "response", "message"); ok {
		if usage, ok := usageFromValue(payload); ok {
			return usage
		}
	}
	return TokenUsage{}
}

// decodeMembers 只解码 JSON 对象正文里指定名字的成员，重名时留最后一个，和
// json.Unmarshal 解到 map 里一致；正文其余部分不解码，因为整个解码一段长回答，
// 要花掉它大小好几倍的内存。凡是 json.Unmarshal 会失败的，ok 都为 false。
func decodeMembers(body []byte, names ...string) (jsonValue, bool) {
	members, _, numbersFit, ok := scanObject(body)
	if !ok || !numbersFit {
		return nil, false
	}
	decoded := jsonValue{}
	for i := len(members) - 1; i >= 0; i-- {
		field := members[i]
		if _, seen := decoded[field.name]; seen || !slices.Contains(names, field.name) {
			continue
		}
		var value any
		if err := json.Unmarshal(body[field.start:field.end], &value); err != nil {
			return nil, false
		}
		decoded[field.name] = value
	}
	return decoded, true
}

// IsSSEContentType 判断 content type 是否表示 SSE 流。
func IsSSEContentType(contentType string) bool {
	return strings.Contains(strings.ToLower(contentType), "event-stream")
}

func sseBytesLineHasVisibleToken(line []byte) bool {
	line = bytes.TrimSuffix(line, []byte("\r"))
	data, ok := sseDataBytes(line)
	if !ok || len(data) == 0 || bytes.Equal(data, []byte("[DONE]")) {
		return false
	}
	var payload jsonValue
	if err := json.Unmarshal(data, &payload); err != nil {
		return false
	}
	return jsonHasVisibleToken(payload)
}

func isTerminalSSEEventType(eventType string) bool {
	switch eventType {
	case "response.completed", "response.failed", "response.incomplete",
		"response.cancelled", "message_stop", "error":
		return true
	default:
		return false
	}
}

func isTerminalSSEEventLine(line []byte) bool {
	name, found := bytes.CutPrefix(bytes.TrimSpace(line), []byte("event:"))
	return found && isTerminalSSEEventType(strings.TrimSpace(string(name)))
}

// sseBytesLineIsTerminal 判断这一行是否结束了流，依据是 `event:` 的名字、data
// 载荷的 `type`，或 `[DONE]`。
func sseBytesLineIsTerminal(line []byte) bool {
	line = bytes.TrimSuffix(line, []byte("\r"))
	if isTerminalSSEEventLine(line) {
		return true
	}
	data, ok := sseDataBytes(line)
	if !ok {
		return false
	}
	if bytes.Equal(data, []byte("[DONE]")) {
		return true
	}

	var payload jsonValue
	if err := json.Unmarshal(data, &payload); err != nil {
		return false
	}
	eventType, _ := payload["type"].(string)
	return isTerminalSSEEventType(eventType)
}

// sseObservation 在流的字节经过时，累积从中看到的信息。
type sseObservation struct {
	lineBuf      []byte
	lineOverflow bool
	// lineKind 表示正在读的这行有没有用。只有 data: 和 event: 行有用，其他的
	// （比如一整份 JSON 正文）不缓冲。
	lineKind                sseLineKind
	firstTokenMs            *int32
	terminalEventPending    bool
	terminalEventSeen       bool
	usage                   usageReport
	responseReasoningEffort *string
	responseID              string
	// streamError 是错误事件报告的失败，流正常结束时为 nil。streamErrorFault
	// 表示是否该怪渠道。
	streamError      *string
	streamErrorFault bool
	// upstreamFault 由 errorFramer 置位，表示它包成事件的那个错误不怪请求。这要
	// 算在渠道头上，和什么都没说就结束的流一样。
	upstreamFault bool
	// overflowTail 保留过长而没法缓冲的行的末尾，超大事件的用量就在那里。
	overflowTail []byte
	// finalUsageSeen 在 message_start 以外的事件给出用量时置位；message_start
	// 的输出计数只是占位。outputEstimate 估算流的增量带了多少 token，流在给出
	// 用量之前就被放弃时按它计费。
	finalUsageSeen bool
	outputEstimate int64
}

// tokenUsage 是流到目前为止报告的用量。
func (o *sseObservation) tokenUsage() TokenUsage { return o.usage.usage() }

// observeLine 把一个完整的行计入观察结果。elapsedMs 返回请求已经跑了多久，用来
// 算首字耗时。
func (o *sseObservation) observeLine(line []byte, elapsedMs func() int32) {
	lineWithoutCR := bytes.TrimSuffix(line, []byte("\r"))
	if len(lineWithoutCR) == 0 {
		if o.terminalEventPending {
			o.terminalEventSeen = true
		}
		o.terminalEventPending = false
		return
	}

	if !o.terminalEventSeen && isTerminalSSEEventLine(lineWithoutCR) {
		o.terminalEventPending = true
	}

	data, ok := sseDataBytes(lineWithoutCR)
	if !ok || len(data) == 0 {
		return
	}
	if bytes.Equal(data, []byte("[DONE]")) {
		if !o.terminalEventSeen {
			o.terminalEventPending = true
		}
		return
	}

	var payload jsonValue
	if err := json.Unmarshal(data, &payload); err != nil {
		return
	}
	if !o.terminalEventSeen {
		if eventType, _ := payload["type"].(string); isTerminalSSEEventType(eventType) {
			o.terminalEventPending = true
		}
	}
	if o.firstTokenMs == nil && jsonHasVisibleToken(payload) {
		measured := elapsedMs()
		o.firstTokenMs = &measured
	}
	if o.responseID == "" {
		o.responseID, _ = valueAt(payload, "response", "id").(string)
		if o.responseID == "" {
			o.responseID, _ = payload["id"].(string)
		}
	}
	o.usage.add(payload)
	if usageObject(payload) != nil && payload["type"] != "message_start" {
		o.finalUsageSeen = true
	}
	o.outputEstimate += estimateDeltaTokens(payload)
	if o.streamError == nil {
		if message, fault, ok := streamErrorFromValue(payload); ok {
			o.streamError = &message
			o.streamErrorFault = fault || o.upstreamFault
		}
	}
	if o.responseReasoningEffort == nil {
		if effort, ok := responseReasoningEffortFromValue(payload); ok {
			o.responseReasoningEffort = &effort
		}
	}
}

// observeChunk 把数据块拆成行，末尾不完整的一行先缓冲。
func (o *sseObservation) observeChunk(chunk []byte, elapsedMs func() int32) {
	for len(chunk) > 0 {
		newlineIndex := bytes.IndexByte(chunk, '\n')
		var segment []byte
		completeLine := newlineIndex >= 0
		if completeLine {
			segment = chunk[:newlineIndex]
			chunk = chunk[newlineIndex+1:]
		} else {
			segment = chunk
			chunk = nil
		}

		if o.lineKind == sseLineUndecided && !o.lineOverflow {
			o.lineKind = classifySSELine(o.lineBuf, segment)
			if o.lineKind == sseLineIgnored {
				o.lineBuf = o.lineBuf[:0]
			}
		}

		// 过长的行直接丢弃，不缓冲，一直丢到它的换行符到来。只留末尾一段，用来
		// 读用量。
		switch {
		case o.lineKind == sseLineIgnored:
			// 这种行里的内容一概不读。
		case o.lineOverflow:
			o.keepOverflowTail(segment)
		case len(o.lineBuf)+len(segment) <= maxSSEEventBytes:
			o.lineBuf = append(o.lineBuf, segment...)
		default:
			o.overflowTail = o.overflowTail[:0]
			o.keepOverflowTail(o.lineBuf)
			o.keepOverflowTail(segment)
			o.lineBuf = o.lineBuf[:0]
			o.lineOverflow = true
		}

		if completeLine {
			switch {
			case o.lineKind == sseLineIgnored:
			case o.lineOverflow:
				o.observeOversizedTail()
			default:
				o.observeLine(o.lineBuf, elapsedMs)
			}
			o.lineBuf = o.lineBuf[:0]
			o.lineOverflow = false
			o.lineKind = sseLineUndecided
		}
	}
}

// sseLineKind 按行首的字节给行分类。
type sseLineKind uint8

const (
	sseLineUndecided sseLineKind = iota
	sseLineRead
	sseLineIgnored
)

// classifySSELine 看一行怎么开头，先看已缓冲的字节，再看刚到的。行首空白的跳过
// 方式和 sseDataBytes 一样，所以只有 observeLine 也读不到东西的行才会忽略。
func classifySSELine(buffered, arriving []byte) sseLineKind {
	var head [64]byte
	n := copy(head[:], buffered)
	n += copy(head[n:], arriving)
	rest := bytes.TrimLeftFunc(head[:n], unicode.IsSpace)
	if len(rest) == 0 || (rest[0] >= utf8.RuneSelf && !utf8.FullRune(rest)) {
		// 目前只有空白，或者有个字符被截断：等后面的数据。
		return sseLineUndecided
	}
	for _, field := range [...]string{"data:", "event:"} {
		if bytes.HasPrefix(rest, []byte(field)) {
			return sseLineRead
		}
		if len(rest) < len(field) && string(rest) == field[:len(rest)] {
			return sseLineUndecided
		}
	}
	return sseLineIgnored
}

// overflowTailBytes 是过长的行在末尾保留多少字节。
const overflowTailBytes = 64 << 10

func (o *sseObservation) keepOverflowTail(segment []byte) {
	o.overflowTail = append(o.overflowTail, segment...)
	if excess := len(o.overflowTail) - overflowTailBytes; excess > 0 {
		o.overflowTail = append(o.overflowTail[:0], o.overflowTail[excess:]...)
	}
}

// observeOversizedTail 从过长、没法解析的行末尾读取用量。生成的图片和它的用量在
// 同一个事件里，图片一大就把事件撑出缓冲，用量跟着丢掉，请求也就没计费。用量
// 对象排在图片数据之后，而图片数据是 base64，里面没有引号，不会误认成键。
func (o *sseObservation) observeOversizedTail() {
	tail := o.overflowTail
	o.overflowTail = o.overflowTail[:0]

	index := bytes.LastIndex(tail, []byte(`"usage":`))
	if index < 0 {
		return
	}
	var usage jsonValue
	decoder := json.NewDecoder(bytes.NewReader(tail[index+len(`"usage":`):]))
	if err := decoder.Decode(&usage); err != nil || usage == nil {
		return
	}
	o.usage.add(jsonValue{"usage": usage})
	o.finalUsageSeen = true
}

// finish 把末尾不完整的一行也计入观察，并确认待定的终止事件。
func (o *sseObservation) finish(elapsedMs func() int32) {
	switch {
	case o.lineKind == sseLineIgnored:
	case o.lineOverflow:
		o.observeOversizedTail()
	case len(o.lineBuf) > 0:
		o.observeLine(o.lineBuf, elapsedMs)
	}
	o.lineBuf = o.lineBuf[:0]
	o.lineOverflow = false
	o.lineKind = sseLineUndecided

	if o.terminalEventPending {
		o.terminalEventSeen = true
		o.terminalEventPending = false
	}
}

// ExtractResponseReasoningEffort 读取响应报告的思考强度。
func ExtractResponseReasoningEffort(rawBody []byte, contentType string) *string {
	if strings.Contains(contentType, "event-stream") || bytes.HasPrefix(rawBody, []byte("data:")) {
		var reported *string
		forEachSSELine(rawBody, func(line []byte) bool {
			data, ok := sseDataBytes(line)
			if !ok {
				return true
			}
			var payload jsonValue
			if err := json.Unmarshal(bytes.TrimSpace(data), &payload); err != nil {
				return true
			}
			if effort, ok := responseReasoningEffortFromValue(payload); ok {
				reported = &effort
				return false
			}
			return true
		})
		return reported
	}

	payload, ok := decodeMembers(rawBody, "response", "reasoning")
	if !ok {
		return nil
	}
	if effort, ok := responseReasoningEffortFromValue(payload); ok {
		return &effort
	}
	return nil
}

// responseCapture 保留正文开头有限的一段，同时统计真实长度。
type responseCapture struct {
	bytes      []byte
	byteLength int
	limit      int
}

func newResponseCapture(limit int) *responseCapture {
	return &responseCapture{limit: limit}
}

func (c *responseCapture) push(chunk []byte) {
	c.byteLength += len(chunk)
	remaining := c.limit - len(c.bytes)
	if remaining <= 0 {
		return
	}
	c.bytes = append(c.bytes, chunk[:min(len(chunk), remaining)]...)
}

// formatEffort 把思考强度的值转成文本，值可能是字符串、数字或布尔。
func formatEffort(value any) (string, bool) {
	switch typed := value.(type) {
	case string:
		trimmed := strings.TrimSpace(typed)
		return trimmed, trimmed != ""
	case float64:
		if typed == float64(int64(typed)) {
			return strconv.FormatInt(int64(typed), 10), true
		}
		return strconv.FormatFloat(typed, 'f', -1, 64), true
	case bool:
		return strconv.FormatBool(typed), true
	default:
		return "", false
	}
}
