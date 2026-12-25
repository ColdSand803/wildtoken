package proxy

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/liguangsheng/wildtoken/internal/models"
)

func int32Value(t *testing.T, value *int32) any {
	t.Helper()
	if value == nil {
		return nil
	}
	return *value
}

func TestStreamingChatRequestIncludesUsageAndPreservesOptions(t *testing.T) {
	body := []byte(`{"model":"requested-model","stream":true,"stream_options":{"include_obfuscation":true}}`)

	prepared := PrepareUpstreamBody(body, ptrTo("upstream-model"), "chat/completions", nil)

	var decoded map[string]any
	if err := json.Unmarshal(prepared, &decoded); err != nil {
		t.Fatalf("decode prepared body: %v", err)
	}
	if decoded["model"] != "upstream-model" {
		t.Errorf("model = %v, want the forward model", decoded["model"])
	}
	options, ok := decoded["stream_options"].(map[string]any)
	if !ok {
		t.Fatalf("stream_options missing: %s", prepared)
	}
	if options["include_usage"] != true {
		t.Error("include_usage was not requested")
	}
	if options["include_obfuscation"] != true {
		t.Error("an existing stream option was dropped")
	}
}

// 有些 SDK 把没设的选项都写成 null。解码出来是 nil map，以前接着往里写就 panic，
// 连接也跟着断了。
func TestANullStreamOptionsStillRequestsUsage(t *testing.T) {
	prepared := PrepareUpstreamBody([]byte(`{"model":"m","stream":true,"stream_options":null}`),
		nil, "chat/completions", nil)

	var decoded struct {
		StreamOptions map[string]any `json:"stream_options"`
	}
	if err := json.Unmarshal(prepared, &decoded); err != nil {
		t.Fatalf("decode prepared body: %v", err)
	}
	if decoded.StreamOptions["include_usage"] != true {
		t.Errorf("stream_options = %v, want include_usage requested", decoded.StreamOptions)
	}
}

func TestUsageOptionIsNotAddedToOtherOrNonStreamingRequests(t *testing.T) {
	for _, testCase := range []struct{ path, body string }{
		{"chat/completions", `{"model":"m","stream":false}`},
		{"responses", `{"model":"m","stream":true}`},
	} {
		prepared := PrepareUpstreamBody([]byte(testCase.body), nil, testCase.path, nil)
		var decoded map[string]any
		if err := json.Unmarshal(prepared, &decoded); err != nil {
			t.Fatalf("decode %s: %v", testCase.path, err)
		}
		if _, present := decoded["stream_options"]; present {
			t.Errorf("%s gained stream_options: %s", testCase.path, prepared)
		}
	}
}

func TestExtractsReasoningEffortFromOpenAIAndAnthropicRequests(t *testing.T) {
	for _, testCase := range []struct {
		body string
		want any
	}{
		{`{"reasoning_effort":"high"}`, "high"},
		{`{"reasoning":{"effort":"medium"}}`, "medium"},
		{`{"thinking":{"type":"adaptive"},"output_config":{"effort":"xhigh"}}`, "xhigh"},
		{`{"thinking":{"type":"disabled"},"output_config":{"effort":"  high  "}}`, "high"},
		{`{"output_config":{"effort":"  "}}`, nil},
	} {
		effort := ExtractReasoningEffort([]byte(testCase.body))
		var got any
		if effort != nil {
			got = *effort
		}
		if got != testCase.want {
			t.Errorf("body %s gave %v, want %v", testCase.body, got, testCase.want)
		}
	}
}

func TestOpenAIReasoningEffortTakesPrecedenceOverAnthropicOutputConfig(t *testing.T) {
	body := []byte(`{"reasoning_effort":"low","reasoning":{"effort":"medium"},"output_config":{"effort":"high"}}`)
	effort := ExtractReasoningEffort(body)
	if effort == nil || *effort != "low" {
		t.Errorf("effort = %v, want low", effort)
	}
}

func assertUsage(t *testing.T, usage TokenUsage, want map[string]any) {
	t.Helper()
	got := map[string]any{
		"prompt":            int32Value(t, usage.PromptTokens),
		"completion":        int32Value(t, usage.CompletionTokens),
		"total":             int32Value(t, usage.TotalTokens),
		"prompt_cached":     int32Value(t, usage.PromptCachedTokens),
		"cache_creation":    int32Value(t, usage.CacheCreationTokens),
		"completion_reason": int32Value(t, usage.CompletionReasoningTokens),
	}
	for key, expected := range want {
		if got[key] != expected {
			t.Errorf("%s = %v, want %v", key, got[key], expected)
		}
	}
}

// 整段缓冲的流和实时流读法相同：message_start 报过的输入，遇到只带输出的
// message_delta 也要留住。
func TestBufferedStreamUsageMergesSplitReports(t *testing.T) {
	body := []byte(`data: {"type":"message_start","message":{"usage":` +
		`{"input_tokens":40,"cache_read_input_tokens":60,"output_tokens":1}}}` + "\n\n" +
		`data: {"type":"message_delta","usage":{"output_tokens":9}}` + "\n\n")

	// Anthropic 的输入只算没命中缓存的部分，所以要加上缓存读取。
	assertUsage(t, ExtractUsage(body, "text/event-stream"), map[string]any{
		"prompt": int32(100), "completion": int32(9), "total": int32(109),
		"prompt_cached": int32(60),
	})
}

func TestExtractsUsageFromCodexResponsesCompletionEvent(t *testing.T) {
	response := []byte(`data: {"type":"response.completed","response":{"usage":{"input_tokens":99424,"output_tokens":440,"total_tokens":99864,"input_tokens_details":{"cached_tokens":12000},"output_tokens_details":{"reasoning_tokens":128}}}}

`)

	// OpenAI Responses 和 Codex 报的输入、输出已经是全量，缓存和思考字段只是
	// 其中的一部分。
	assertUsage(t, ExtractUsage(response, "text/event-stream"), map[string]any{
		"prompt": int32(99424), "completion": int32(440), "total": int32(99864),
		"prompt_cached": int32(12000), "cache_creation": nil,
		"completion_reason": int32(128),
	})
}

func TestOpenAIChatCompletionsUsageKeepsDetailsAsSubsets(t *testing.T) {
	// OpenAI 官方的 Chat Completions：
	//   prompt_tokens 已含 cached_tokens
	//   completion_tokens 已含 reasoning_tokens
	//   total_tokens = prompt + completion，给了就以它为准
	// 明细绝不能再加进主列。
	body := []byte(`{"usage":{"prompt_tokens":2006,"completion_tokens":300,"total_tokens":2306,
        "prompt_tokens_details":{"cached_tokens":1920,"cache_write_tokens":80},
        "completion_tokens_details":{"reasoning_tokens":128}}}`)

	assertUsage(t, ExtractUsage(body, "application/json"), map[string]any{
		"prompt": int32(2006), "completion": int32(300), "total": int32(2306),
		"prompt_cached": int32(1920), "cache_creation": int32(80),
		"completion_reason": int32(128),
	})
}

func TestOpenAIResponsesUsageDoesNotDoubleCountCachedOrReasoning(t *testing.T) {
	body := []byte(`{"usage":{"input_tokens":75,"input_tokens_details":{"cached_tokens":0},
        "output_tokens":1186,"output_tokens_details":{"reasoning_tokens":1024},"total_tokens":1261}}`)

	assertUsage(t, ExtractUsage(body, "application/json"), map[string]any{
		"prompt": int32(75), "completion": int32(1186), "total": int32(1261),
		"prompt_cached": int32(0), "completion_reason": int32(1024),
	})
}

// LiteLLM 按 OpenAI 的格式应答，旁边再附上 Anthropic 的缓存字段。prompt_tokens
// 已经含缓存，不能再加一遍。
func TestLiteLLMUsageKeepsOpenAIsInclusivePrompt(t *testing.T) {
	body := []byte(`{"usage":{"prompt_tokens":12012,"completion_tokens":5,"total_tokens":12017,
        "prompt_tokens_details":{"cached_tokens":12000},
        "cache_creation_input_tokens":0,"cache_read_input_tokens":12000}}`)

	assertUsage(t, ExtractUsage(body, "application/json"), map[string]any{
		"prompt": int32(12012), "completion": int32(5), "total": int32(12017),
		"prompt_cached": int32(12000), "cache_creation": int32(0),
	})
}

func TestAggregatesAnthropicStyleInputWithoutAddingThinking(t *testing.T) {
	// Anthropic 官方：
	//   input  = input_tokens + cache_creation + cache_read
	//   output = output_tokens，已含思考部分
	//   total  = input + output
	// 代理若在顶层给出 thinking_tokens，那也只是明细。
	body := []byte(`{"usage":{"input_tokens":100,"output_tokens":40,
        "cache_creation_input_tokens":20,"cache_read_input_tokens":30,"thinking_tokens":15}}`)

	assertUsage(t, ExtractUsage(body, "application/json"), map[string]any{
		"prompt": int32(150), "completion": int32(40), "total": int32(190),
		"prompt_cached": int32(30), "cache_creation": int32(20),
		"completion_reason": int32(15),
	})
}

func TestNestedThinkingTokensAreBreakdownNotAddedTwice(t *testing.T) {
	// output_tokens_details.thinking_tokens 是 output_tokens 的一部分。
	body := []byte(`{"usage":{"input_tokens":100,"output_tokens":503,
        "cache_creation_input_tokens":50,"cache_read_input_tokens":25,
        "output_tokens_details":{"thinking_tokens":312}}}`)

	assertUsage(t, ExtractUsage(body, "application/json"), map[string]any{
		"prompt": int32(175), "completion": int32(503), "total": int32(678),
		"completion_reason": int32(312),
	})
}

func TestRecognizesSSEProtocolTerminalEvents(t *testing.T) {
	for _, line := range []string{
		"data: [DONE]",
		"event: response.completed",
		`data: {"type":"response.failed"}`,
		"event: message_stop",
		"event: error",
	} {
		if !sseBytesLineIsTerminal([]byte(line)) {
			t.Errorf("%q was not recognized as terminal", line)
		}
	}

	if sseBytesLineIsTerminal([]byte("event: response.output_item.done")) {
		t.Error("a non-terminal event was treated as terminal")
	}
}

func TestBuildUpstreamURLAvoidsDuplicatingTheVersionSegment(t *testing.T) {
	for _, testCase := range []struct{ base, path, query, want string }{
		{"https://api.example.com", "responses", "", "https://api.example.com/v1/responses"},
		{"https://api.example.com/", "/responses", "", "https://api.example.com/v1/responses"},
		{"https://api.example.com/v1", "responses", "", "https://api.example.com/v1/responses"},
		{"https://api.example.com/v1/", "responses", "", "https://api.example.com/v1/responses"},
		{"https://api.example.com", "models", "limit=5", "https://api.example.com/v1/models?limit=5"},
	} {
		upstream := models.UpstreamRow{BaseURL: testCase.base}
		if got := BuildUpstreamURL(&upstream, testCase.path, testCase.query); got != testCase.want {
			t.Errorf("base %q path %q gave %q, want %q",
				testCase.base, testCase.path, got, testCase.want)
		}
	}
}

func upstreamWithHeaders(t *testing.T, baseURL, extraHeaders string) models.UpstreamRow {
	t.Helper()
	key := "upstream-secret"
	return models.UpstreamRow{
		Name:         "channel",
		BaseURL:      baseURL,
		APIKey:       &key,
		ExtraHeaders: extraHeaders,
	}
}

func TestAnthropicMessagesUsesUpstreamAPIKeyAndHidesTheDownstreamKey(t *testing.T) {
	downstream := http.Header{}
	downstream.Set("x-api-key", "downstream-secret")
	upstream := upstreamWithHeaders(t, "https://api.anthropic.com", "{}")

	headers, err := BuildForwardHeaders(downstream, &upstream, "messages")
	if err != nil {
		t.Fatalf("build headers: %v", err)
	}
	if headers["x-api-key"] != "upstream-secret" {
		t.Errorf("x-api-key = %q, want the channel key", headers["x-api-key"])
	}
	if headers["anthropic-version"] != "2023-06-01" {
		t.Errorf("anthropic-version = %q, want the default", headers["anthropic-version"])
	}
	if _, present := headers["authorization"]; present {
		t.Error("an Anthropic request carried an authorization header")
	}
}

func TestChannelHeadersOverrideDownstreamAndGeneratedCredentialsCaseInsensitively(t *testing.T) {
	downstream := http.Header{}
	downstream.Set("user-agent", "downstream-agent")
	downstream.Set("x-request-id", "request-123")
	downstream.Set("authorization", "downstream-secret")

	upstream := upstreamWithHeaders(t, "https://example.test", `{
        "UsEr-AgEnT": "channel-agent",
        "AUTHORIZATION": "Token channel-credential",
        "X-Trace-Id": "channel-trace",
        "X-Upstream-Request": "{client_header:X-Request-Id}",
        "X-Missing": "{client_header:X-Not-Present}"
    }`)

	headers, err := BuildForwardHeaders(downstream, &upstream, "responses")
	if err != nil {
		t.Fatalf("build headers: %v", err)
	}

	for name, want := range map[string]string{
		"user-agent":         "channel-agent",
		"authorization":      "Token channel-credential",
		"x-trace-id":         "channel-trace",
		"x-upstream-request": "request-123",
	} {
		if headers[name] != want {
			t.Errorf("%s = %q, want %q", name, headers[name], want)
		}
	}
	// 占位符指向的请求头不存在时，不产生任何头。
	if _, present := headers["x-missing"]; present {
		t.Error("an unresolved placeholder produced a header")
	}

	// 头名统一成小写，上游不会收到只差大小写的重复头。
	authorizationKeys := 0
	for name := range headers {
		if strings.EqualFold(name, "authorization") {
			authorizationKeys++
		}
	}
	if authorizationKeys != 1 {
		t.Errorf("found %d authorization keys, want exactly 1", authorizationKeys)
	}
}

// 渠道里存的 Accept-Encoding 覆盖一律忽略，照抄客户端的也一样：用量要从正文文本
// 里读，而传输层不会替我们解压。
func TestAnAcceptEncodingOverrideIsIgnored(t *testing.T) {
	downstream := http.Header{}
	downstream.Set("accept-encoding", "gzip, br")
	upstream := upstreamWithHeaders(t, "https://example.test", `{
        "Accept-Encoding": "{client_header:Accept-Encoding}"
    }`)

	headers, err := BuildForwardHeaders(downstream, &upstream, "responses")
	if err != nil {
		t.Fatalf("build headers: %v", err)
	}
	if headers["accept-encoding"] != "identity" {
		t.Errorf("accept-encoding = %q, want identity", headers["accept-encoding"])
	}
}

func TestHeaderOverrideValidationRejectsAmbiguousOrTransportHeaders(t *testing.T) {
	duplicate := map[string]string{"Authorization": "one", "authorization": "two"}
	err := ValidateHeaderOverrides(duplicate)
	if err == nil || !strings.Contains(err.Error(), "duplicate Header") {
		t.Errorf("duplicate names gave %v, want a duplicate-header error", err)
	}

	for _, overrides := range []map[string]string{
		{"Host": "example.test"},
		{"Connection": "keep-alive"},
		{"X-Test": "one\r\ntwo"},
		{"X-Test": "prefix-{client_header:X-Request-Id}"},
		{"X-Test": "{client_header:Authorization}"},
		{"X-Real-Client": "evo"},
		{"X-Test": "{client_header:X-Real-Client}"},
	} {
		if err := ValidateHeaderOverrides(overrides); err == nil {
			t.Errorf("overrides %v were accepted", overrides)
		}
	}

	// 格式正确的覆盖照常接受。
	if err := ValidateHeaderOverrides(map[string]string{
		"X-Trace": "value", "X-Copy": "{client_header:X-Request-Id}",
	}); err != nil {
		t.Errorf("a valid override was rejected: %v", err)
	}
}

// 调用方声明的客户端只供网关记日志。上游只看得到 user-agent，声明的内容往往和
// 它矛盾。
func TestADeclaredClientIsNotForwarded(t *testing.T) {
	downstream := http.Header{}
	downstream.Set("user-agent", "pi/1.9.0")
	downstream.Set("X-Real-Client", "evo")
	upstream := upstreamWithHeaders(t, "https://example.test", "{}")

	headers, err := BuildForwardHeaders(downstream, &upstream, "responses")
	if err != nil {
		t.Fatalf("build headers: %v", err)
	}
	if _, present := headers["x-real-client"]; present {
		t.Error("the declared client reached the upstream")
	}
	if headers["user-agent"] != "pi/1.9.0" {
		t.Errorf("user-agent = %q, want the caller's", headers["user-agent"])
	}
}

func TestConnectionNominatedHeadersAreNotForwardedOrReintroduced(t *testing.T) {
	downstream := http.Header{}
	downstream.Set("connection", "x-hop, keep-alive")
	downstream.Set("x-hop", "downstream-value")

	upstream := upstreamWithHeaders(t, "https://example.test", `{
        "X-Hop": "channel-value",
        "X-Remapped-Hop": "{client_header:X-Hop}",
        "X-End-To-End": "kept"
    }`)

	headers, err := BuildForwardHeaders(downstream, &upstream, "responses")
	if err != nil {
		t.Fatalf("build headers: %v", err)
	}

	for _, name := range []string{"connection", "x-hop", "x-remapped-hop"} {
		if _, present := headers[name]; present {
			t.Errorf("a connection-nominated header survived: %s", name)
		}
	}
	if headers["x-end-to-end"] != "kept" {
		t.Errorf("an end-to-end header was dropped: %v", headers)
	}
}

func TestResponseCaptureRetainsOnlyTheConfiguredPrefix(t *testing.T) {
	capture := newResponseCapture(5)
	capture.push([]byte("abc"))
	capture.push([]byte("defgh"))

	if string(capture.bytes) != "abcde" {
		t.Errorf("captured %q, want the first 5 bytes", capture.bytes)
	}
	if capture.byteLength != 8 {
		t.Errorf("byte length = %d, want the full 8", capture.byteLength)
	}
}

func TestObservationExtractsTerminalMetadataAfterTheSnapshotLimit(t *testing.T) {
	capture := newResponseCapture(8)
	observation := &sseObservation{}
	measure := func() int32 { return 1 }

	first := []byte(`data: {"type":"response.output_text.delta","delta":"hello"}` + "\n\n")
	terminal := []byte(`data: {"type":"response.completed","response":{"reasoning":{"effort":"high"},` +
		`"usage":{"input_tokens":11,"output_tokens":7,"total_tokens":18,` +
		`"input_tokens_details":{"cached_tokens":3},"cache_creation_input_tokens":5,` +
		`"output_tokens_details":{"reasoning_tokens":2}}}}` + "\n\n")

	response := append(append([]byte{}, first...), terminal...)
	for start := 0; start < len(response); start += 3 {
		chunk := response[start:min(start+3, len(response))]
		capture.push(chunk)
		observation.observeChunk(chunk, measure)
	}

	// 落在快照上限之后的事件，元数据照样要读出来。
	if len(capture.bytes) != 8 {
		t.Errorf("captured %d bytes, want the 8-byte limit", len(capture.bytes))
	}
	if capture.byteLength != len(first)+len(terminal) {
		t.Errorf("byte length = %d, want the full stream length", capture.byteLength)
	}
	assertUsage(t, observation.tokenUsage(), map[string]any{
		"prompt": int32(11), "completion": int32(7), "total": int32(18),
		"prompt_cached": int32(3), "cache_creation": int32(5),
		"completion_reason": int32(2),
	})
	if observation.responseReasoningEffort == nil || *observation.responseReasoningEffort != "high" {
		t.Errorf("effort = %v, want high", observation.responseReasoningEffort)
	}
	if observation.firstTokenMs == nil {
		t.Error("no first token was observed")
	}
	if !observation.terminalEventSeen {
		t.Error("the terminal event was not observed")
	}
}

func TestObservationRecognizesTerminalEventNameOnSeparateLine(t *testing.T) {
	observation := &sseObservation{}
	measure := func() int32 { return 1 }

	observation.observeChunk([]byte("event: response.completed\r\n"), measure)
	if !observation.terminalEventPending || observation.terminalEventSeen {
		t.Fatal("terminal event name was not held pending until its blank line")
	}
	observation.observeChunk([]byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"done\"}\r\n\r\n"), measure)
	if !observation.terminalEventSeen {
		t.Error("terminal event was not completed by the blank line")
	}
	if observation.firstTokenMs == nil {
		t.Error("data payload was not observed for its visible token")
	}
}

func TestObservationDiscardsAndRecoversFromAnOversizedEventLine(t *testing.T) {
	observation := &sseObservation{}
	measure := func() int32 { return 1 }

	oversized := make([]byte, maxSSEEventBytes+1)
	copy(oversized, "data: ")
	for i := len("data: "); i < len(oversized); i++ {
		oversized[i] = 'x'
	}
	observation.observeChunk(oversized, measure)
	if !observation.lineOverflow {
		t.Error("an oversized line did not trip the overflow guard")
	}
	if len(observation.lineBuf) != 0 {
		t.Error("an oversized line was buffered")
	}

	// 下一个换行结束这条丢弃的行，之后继续观察。
	observation.observeChunk([]byte("\ndata: [DONE]\n\n"), measure)
	if observation.lineOverflow {
		t.Error("the overflow guard did not reset")
	}
	if len(observation.lineBuf) != 0 {
		t.Error("the line buffer was not cleared")
	}
	if !observation.terminalEventSeen {
		t.Error("the stream did not recover to observe the terminal event")
	}
}

// 只读 data: 和 event: 行，其他行不缓冲、直接放过，哪怕是一整段 JSON 正文。
func TestObservationIgnoresLinesThatCannotMatter(t *testing.T) {
	measure := func() int32 { return 1 }
	body := []byte(`{"id":"msg","content":"` + strings.Repeat("x", 1<<20) + `"}`)

	var observation sseObservation
	for start := 0; start < len(body); start += 32 << 10 {
		observation.observeChunk(body[start:min(start+32<<10, len(body))], measure)
		if cap(observation.lineBuf) > 64 {
			t.Fatalf("buffered %d bytes of a JSON body", cap(observation.lineBuf))
		}
	}

	// data: 行在冒号之前切开，或者切在开头的 Unicode 空白之后，都照样读得到；
	// 注释行和 id: 行不读。
	for _, chunks := range [][]string{
		{"da", "ta: {\"type\":\"message_stop\"}\n\n"},
		{"\u00a0", "data: {\"type\":\"message_stop\"}\n\n"},
		{"\xc2", "\xa0data: {\"type\":\"message_stop\"}\n\n"},
		{"ev", "ent: message_stop\n", "\n"},
	} {
		var observation sseObservation
		for _, chunk := range chunks {
			observation.observeChunk([]byte(chunk), measure)
		}
		if !observation.terminalEventSeen {
			t.Errorf("%q: the terminal event was not read", chunks)
		}
	}
	for _, line := range []string{": ping", "id: 7", "retry: 100", `{"type":"message_stop"}`} {
		var observation sseObservation
		observation.observeChunk([]byte(line+"\n\n"), measure)
		if observation.terminalEventSeen || len(observation.lineBuf) != 0 {
			t.Errorf("%q was read", line)
		}
	}
}

func TestBufferedSSEBodiesAreWalkedWithoutCopyingThem(t *testing.T) {
	usageEvent := `data: {"type":"response.completed","response":{"usage":` +
		`{"input_tokens":11,"output_tokens":7,"total_tokens":18}}}`
	tokenEvent := `data: {"type":"response.output_text.delta","delta":"hi"}`

	// 现在就地遍历正文，重写时容易弄错的就是行边界：末尾有换行、没有换行，以及
	// 代理后面的上游常发的 CRLF。
	for name, body := range map[string]string{
		"trailing newline":    tokenEvent + "\n\n" + usageEvent + "\n\n",
		"no trailing newline": tokenEvent + "\n\n" + usageEvent,
		"crlf":                tokenEvent + "\r\n\r\n" + usageEvent + "\r\n\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			raw := []byte(body)
			assertUsage(t, ExtractUsage(raw, "text/event-stream"), map[string]any{
				"prompt": int32(11), "completion": int32(7), "total": int32(18),
			})
			if !HasVisibleToken(raw) {
				t.Error("a body carrying a delta reported no visible token")
			}
		})
	}

	// 空正文不能当成一行。
	if usage := ExtractUsage(nil, "text/event-stream"); usage.TotalTokens != nil {
		t.Errorf("an empty body reported usage %v", usage.TotalTokens)
	}
	if HasVisibleToken(nil) {
		t.Error("an empty body reported a visible token")
	}
}

func TestAnUnusableUsageFigureIsReportedAbsentRatherThanSubstituted(t *testing.T) {
	// 额度计数器照着这里的数扣。总数为负会当成「没有用量」跳过，token 就白用了；
	// 改成截到最大值，一份坏报告就能花光令牌的全部额度，还会写进库里。两种数
	// 都不该记。
	for name, body := range map[string]string{
		"beyond int32": `{"usage":{"prompt_tokens":1e30,"completion_tokens":5}}`,
		"negative":     `{"usage":{"prompt_tokens":-1,"completion_tokens":5}}`,
	} {
		t.Run(name, func(t *testing.T) {
			usage := ExtractUsage([]byte(body), "application/json")
			if usage.PromptTokens != nil {
				t.Errorf("prompt tokens = %d, want it reported absent", *usage.PromptTokens)
			}
			if usage.TotalTokens != nil && *usage.TotalTokens < 0 {
				t.Errorf("total tokens = %d, want no negative count", *usage.TotalTokens)
			}
		})
	}

	// 不越界的数照常读取。
	usage := ExtractUsage([]byte(`{"usage":{"prompt_tokens":11,"completion_tokens":7}}`),
		"application/json")
	if usage.PromptTokens == nil || *usage.PromptTokens != 11 {
		t.Errorf("prompt tokens = %v, want 11", usage.PromptTokens)
	}
}

func TestEffortMappingRewritesEveryShapeAnEffortCanTake(t *testing.T) {
	mappings := map[string]string{"max": "xhigh"}

	for _, testCase := range []struct{ name, body, want string }{
		{
			name: "openai chat completions",
			body: `{"model":"m","reasoning_effort":"max"}`,
			want: "xhigh",
		},
		{
			name: "responses api",
			body: `{"model":"m","reasoning":{"effort":"max"}}`,
			want: "xhigh",
		},
		{
			name: "anthropic messages",
			body: `{"model":"m","output_config":{"effort":"max"}}`,
			want: "xhigh",
		},
		{
			name: "the match ignores case and padding",
			body: `{"model":"m","output_config":{"effort":"  MAX  "}}`,
			want: "xhigh",
		},
	} {
		prepared := PrepareUpstreamBody([]byte(testCase.body), nil, "messages", mappings)
		effort := ExtractReasoningEffort(prepared)
		if effort == nil || *effort != testCase.want {
			t.Errorf("%s: effort = %v, want %s", testCase.name, effort, testCase.want)
		}
	}
}

func TestEffortMappingLeavesUnmappedAndUnconfiguredRequestsAlone(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		mappings map[string]string
		body     string
	}{
		{"no mapping configured", nil, `{"reasoning_effort":"max"}`},
		{"effort is not in the table", map[string]string{"max": "xhigh"}, `{"reasoning_effort":"low"}`},
		{"request states no effort", map[string]string{"max": "xhigh"}, `{"model":"m"}`},
	} {
		prepared := PrepareUpstreamBody([]byte(testCase.body), nil, "messages", testCase.mappings)
		if string(prepared) != testCase.body {
			t.Errorf("%s: body was rewritten to %s, want it untouched", testCase.name, prepared)
		}
	}
}

// 改写思考强度时，所在对象的其余字段不能丢：只为翻译一个字段，就丢掉旁边的
// thinking 或 budget_tokens，等于改了交给上游的任务。
func TestEffortMappingKeepsTheSiblingsOfTheEffortItRewrites(t *testing.T) {
	body := []byte(`{"model":"m","thinking":{"type":"adaptive"},` +
		`"output_config":{"effort":"max","verbosity":"low"}}`)

	prepared := PrepareUpstreamBody(body, nil, "messages", map[string]string{"max": "xhigh"})

	var decoded map[string]any
	if err := json.Unmarshal(prepared, &decoded); err != nil {
		t.Fatalf("decode prepared body: %v", err)
	}
	outputConfig, ok := decoded["output_config"].(map[string]any)
	if !ok {
		t.Fatalf("output_config was lost: %s", prepared)
	}
	if outputConfig["effort"] != "xhigh" {
		t.Errorf("effort = %v, want xhigh", outputConfig["effort"])
	}
	if outputConfig["verbosity"] != "low" {
		t.Errorf("a sibling of effort was dropped: %s", prepared)
	}
	thinking, ok := decoded["thinking"].(map[string]any)
	if !ok || thinking["type"] != "adaptive" {
		t.Errorf("the thinking block was disturbed: %s", prepared)
	}
}

// 客户端在两处写了思考强度，转给上游时两处必须一致：上游读哪一处是它自己的事。
func TestEffortMappingRewritesEveryEffortARequestStates(t *testing.T) {
	body := []byte(`{"reasoning_effort":"max","output_config":{"effort":"max"}}`)

	prepared := PrepareUpstreamBody(body, nil, "messages", map[string]string{"max": "xhigh"})

	var decoded map[string]any
	if err := json.Unmarshal(prepared, &decoded); err != nil {
		t.Fatalf("decode prepared body: %v", err)
	}
	if decoded["reasoning_effort"] != "xhigh" {
		t.Errorf("reasoning_effort = %v, want xhigh", decoded["reasoning_effort"])
	}
	outputConfig, _ := decoded["output_config"].(map[string]any)
	if outputConfig["effort"] != "xhigh" {
		t.Errorf("output_config.effort = %v, want xhigh", outputConfig["effort"])
	}
}

func TestEffortMappingsFromRowSkipsTheEmptyColumn(t *testing.T) {
	for _, stored := range []string{"", "  ", "{}", "not json"} {
		if mappings := EffortMappingsFromRow(stored); mappings != nil {
			t.Errorf("stored %q gave %v, want no mappings", stored, mappings)
		}
	}
	mappings := EffortMappingsFromRow(`{"max":"xhigh"}`)
	if mappings["max"] != "xhigh" {
		t.Errorf("mappings = %v, want max mapped to xhigh", mappings)
	}
}

// 日志要能说清实际向上游要的是什么强度。否则渠道把 max 改写成 xhigh，留下的记录
// 却说按 max 跑的，而 max 恰恰是谁也没收到的那个。
func TestPrepareRequestRecordsBothTheRequestedAndTheForwardedEffort(t *testing.T) {
	body := []byte(`{"model":"m","output_config":{"effort":"max"}}`)

	for _, testCase := range []struct {
		name          string
		stored        string
		wantRequested string
		wantForwarded string
	}{
		{
			name:          "a channel that rewrites the effort records both sides",
			stored:        `{"max":"xhigh"}`,
			wantRequested: "max",
			wantForwarded: "xhigh",
		},
		{
			name:          "a channel that maps nothing forwards what it was given",
			stored:        `{}`,
			wantRequested: "max",
			wantForwarded: "max",
		},
		{
			name:          "a mapping that does not cover this effort leaves it alone",
			stored:        `{"high":"medium"}`,
			wantRequested: "max",
			wantForwarded: "max",
		},
	} {
		upstream := models.UpstreamRow{
			ID: 1, Name: "channel", BaseURL: "https://api.example.test",
			ExtraHeaders: "{}", EffortMappings: testCase.stored,
		}
		prepared, err := PrepareRequest(http.Header{}, &upstream, "POST", "messages",
			"", nil, body, 4096)
		if err != nil {
			t.Fatalf("%s: prepare: %v", testCase.name, err)
		}
		if prepared.ReasoningEffort == nil || *prepared.ReasoningEffort != testCase.wantRequested {
			t.Errorf("%s: requested effort = %v, want %s",
				testCase.name, prepared.ReasoningEffort, testCase.wantRequested)
		}
		if prepared.UpstreamReasoningEffort == nil ||
			*prepared.UpstreamReasoningEffort != testCase.wantForwarded {
			t.Errorf("%s: forwarded effort = %v, want %s",
				testCase.name, prepared.UpstreamReasoningEffort, testCase.wantForwarded)
		}
	}
}

// 请求没写思考强度，映射表里又没有 "default" 或 "*" 时，日志里不能凭空多出一个。
func TestPrepareRequestLeavesBothEffortsUnsetWhenTheRequestNamesNone(t *testing.T) {
	upstream := models.UpstreamRow{
		ID: 1, Name: "channel", BaseURL: "https://api.example.test",
		ExtraHeaders: "{}", EffortMappings: `{"max":"xhigh"}`,
	}

	prepared, err := PrepareRequest(http.Header{}, &upstream, "POST", "messages",
		"", nil, []byte(`{"model":"m"}`), 4096)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if prepared.ReasoningEffort != nil || prepared.UpstreamReasoningEffort != nil {
		t.Errorf("efforts = %v / %v, want both unset",
			prepared.ReasoningEffort, prepared.UpstreamReasoningEffort)
	}
}

func TestPrepareRequestDefaultsOmittedReasoningEffort(t *testing.T) {
	for _, tc := range []struct {
		name, path, stored, body, wantBody string
		wantRequested, wantForwarded       *string
	}{
		{
			name: "chat completions composes with stream usage", path: "chat/completions",
			stored: `{"default":"max","max":"xhigh"}`,
			body:   `{"model":"m", "stream":true }`,
			wantBody: `{"model":"m", "stream":true,"reasoning_effort":"max",` +
				`"stream_options":{"include_usage":true} }`,
			wantForwarded: ptrTo("max"),
		},
		{
			name: "responses merges wildcard default", path: "responses",
			stored:        `{"*":"max"}`,
			body:          `{"model":"m","reasoning":{"summary": "auto" }}`,
			wantBody:      `{"model":"m","reasoning":{"summary": "auto","effort":"max" }}`,
			wantForwarded: ptrTo("max"),
		},
		{
			name: "messages creates output config and prefers default", path: "messages",
			stored:        `{"*":"high","default":"max"}`,
			body:          `{"model":"m","thinking":{"type":"adaptive"}}`,
			wantBody:      `{"model":"m","thinking":{"type":"adaptive"},"output_config":{"effort":"max"}}`,
			wantForwarded: ptrTo("max"),
		},
		{
			name: "null reasoning object", path: "responses",
			stored: `{"default":"max"}`, body: `{"model":"m","reasoning":null}`,
			wantBody: `{"model":"m","reasoning":{"effort":"max"}}`, wantForwarded: ptrTo("max"),
		},
		{
			name: "blank nested effort", path: "messages",
			stored: `{"*":"max"}`, body: `{"output_config":{"effort":"  ","verbosity":"low"}}`,
			wantBody: `{"output_config":{"effort":"max","verbosity":"low"}}`, wantForwarded: ptrTo("max"),
		},
		{
			name: "null direct effort", path: "chat/completions",
			stored: `{"default":"max"}`, body: `{"reasoning_effort":null}`,
			wantBody: `{"reasoning_effort":"max"}`, wantForwarded: ptrTo("max"),
		},
		{
			name: "exact mapping wins for explicit effort", path: "messages",
			stored: `{"default":"max","*":"max","low":"high"}`, body: `{"output_config":{"effort":"LOW"}}`,
			wantBody: `{"output_config":{"effort":"high"}}`, wantRequested: ptrTo("LOW"), wantForwarded: ptrTo("high"),
		},
		{
			name: "wildcard maps any explicit effort", path: "responses",
			stored: `{"*":"max"}`, body: `{"reasoning":{"effort":"none"}}`,
			wantBody: `{"reasoning":{"effort":"max"}}`, wantRequested: ptrTo("none"), wantForwarded: ptrTo("max"),
		},
		{
			name: "exact mapping takes precedence over wildcard", path: "messages",
			stored: `{"*":"max","low":"high"}`, body: `{"output_config":{"effort":"low"}}`,
			wantBody: `{"output_config":{"effort":"high"}}`, wantRequested: ptrTo("low"), wantForwarded: ptrTo("high"),
		},
		{
			name: "default fills an omitted effort even with wildcard present", path: "responses",
			stored: `{"default":"medium","*":"max"}`, body: `{"model":"m"}`,
			wantBody: `{"model":"m","reasoning":{"effort":"medium"}}`, wantForwarded: ptrTo("medium"),
		},
		{
			name: "wildcard maps an explicit direct effort", path: "chat/completions",
			stored: `{"*":"max"}`, body: `{"reasoning_effort":"none"}`,
			wantBody: `{"reasoning_effort":"max"}`, wantRequested: ptrTo("none"), wantForwarded: ptrTo("max"),
		},
		{
			name: "token counting skips default", path: "messages/count_tokens",
			stored: `{"default":"max"}`, body: `{"model":"m"}`, wantBody: `{"model":"m"}`,
		},
		{
			name: "invalid reasoning object is preserved", path: "responses",
			stored: `{"*":"max"}`, body: `{"reasoning":"unexpected"}`, wantBody: `{"reasoning":"unexpected"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := models.UpstreamRow{
				BaseURL: "https://api.example.test", ExtraHeaders: "{}", EffortMappings: tc.stored,
			}
			prepared, err := PrepareRequest(nil, &upstream, http.MethodPost, tc.path,
				"", nil, []byte(tc.body), 4096)
			if err != nil {
				t.Fatal(err)
			}
			checkPrepared(t, "upstream body", string(prepared.upstreamBody.bytes()), tc.wantBody)
			assertStringPointer(t, "requested effort", prepared.ReasoningEffort, tc.wantRequested)
			assertStringPointer(t, "forwarded effort", prepared.UpstreamReasoningEffort, tc.wantForwarded)
		})
	}
}

func TestPrepareRequestSnapshotsKeepDownstreamAndUpstreamHeadersSeparate(t *testing.T) {
	downstream := http.Header{}
	downstream.Set("host", "gateway.example.test")
	downstream.Set("user-agent", "client-agent")
	downstream.Set("x-request-id", "client-request")
	downstream.Set("authorization", "Bearer downstream-secret")
	key := "upstream-secret"
	upstream := models.UpstreamRow{
		ID: 1, Name: "channel", BaseURL: "https://api.example.test",
		APIKey: &key, ExtraHeaders: `{"User-Agent":"channel-agent","X-Request-Id":"channel-request"}`,
	}
	requestBody := []byte(`{"model":"m"}`)
	prepared, err := PrepareRequestWithDownstreamTarget(downstream, &upstream, http.MethodPost,
		"/v1/responses?upstream=channel&trace=123", "responses", "trace=123", nil,
		requestBody, 4096)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}

	var downstreamSnapshot, upstreamSnapshot struct {
		URL     string            `json:"url"`
		Headers map[string]string `json:"headers"`
	}
	if err := json.Unmarshal(prepared.DownstreamSnapshot.JSON(), &downstreamSnapshot); err != nil {
		t.Fatalf("decode downstream snapshot: %v", err)
	}
	if err := json.Unmarshal(prepared.UpstreamSnapshot.JSON(), &upstreamSnapshot); err != nil {
		t.Fatalf("decode upstream snapshot: %v", err)
	}

	if downstreamSnapshot.URL != "/v1/responses?upstream=channel&trace=123" {
		t.Errorf("downstream URL = %q, want original request target", downstreamSnapshot.URL)
	}
	for name, want := range map[string]string{
		"host":          "gateway.example.test",
		"user-agent":    "client-agent",
		"x-request-id":  "client-request",
		"authorization": "***REDACTED***",
	} {
		if got := downstreamSnapshot.Headers[name]; got != want {
			t.Errorf("downstream %s = %q, want %q", name, got, want)
		}
	}
	if _, present := downstreamSnapshot.Headers["accept-encoding"]; present {
		t.Error("downstream snapshot contains a gateway-generated header")
	}

	if upstreamSnapshot.URL != "https://api.example.test/v1/responses?trace=123" {
		t.Errorf("upstream URL = %q, want forwarded upstream URL", upstreamSnapshot.URL)
	}
	for name, want := range map[string]string{
		"user-agent":      "channel-agent",
		"x-request-id":    "channel-request",
		"authorization":   "***REDACTED***",
		"accept-encoding": "identity",
	} {
		if got := upstreamSnapshot.Headers[name]; got != want {
			t.Errorf("upstream %s = %q, want %q", name, got, want)
		}
	}
}

// 生成的图片和它的用量在同一个事件里。图片一大，这一行就超出缓冲，以前用量也
// 跟着丢了。
func TestTheUsageOfAnOversizedEventIsStillRead(t *testing.T) {
	image := strings.Repeat("A", maxSSEEventBytes+1024)
	stream := []byte(`data: {"type":"image_generation.completed","b64_json":"` + image +
		`","usage":{"input_tokens":10,"output_tokens":20,"total_tokens":30}}` + "\n\n")

	var observation sseObservation
	for chunk := range slices.Chunk(stream, 32<<10) {
		observation.observeChunk(chunk, func() int32 { return 0 })
	}
	observation.finish(func() int32 { return 0 })

	if total := observation.tokenUsage().TotalTokens; total == nil || *total != 30 {
		t.Errorf("total = %v, want 30", int32Value(t, total))
	}
}
