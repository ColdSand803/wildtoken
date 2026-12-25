package models

import "testing"

func TestProxyPathIsDerivedOneWay(t *testing.T) {
	for input, want := range map[string]string{
		"/v1/messages":         "messages",
		"/v1/messages/":        "messages",
		"/v1/chat/completions": "chat/completions",
		"/v1/models":           "models",
		"/v1":                  "",
		"/v1/":                 "",
		// chi 不规整路径，调用方可以发来这些写法。以前同一个请求，转发代码当成
		// Anthropic，鉴权中间件却当成 OpenAI。
		"/v1//messages":    "messages",
		"//v1//messages//": "messages",
		// 前缀是完整的一段，所以更长的第一段会保留下来。
		"/v1beta/messages": "v1beta/messages",
		"/v1/v1/messages":  "v1/messages",
	} {
		if got := ProxyPath(input); got != want {
			t.Errorf("ProxyPath(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestAnthropicMessagesIsRecognisedThroughTheSameDerivation(t *testing.T) {
	// 子资源属于同一个 API：Claude Code 调用 count_tokens 时，用的是和 messages
	// 相同的 x-api-key。
	for _, path := range []string{"/v1/messages", "/v1//messages", "/v1/messages/",
		"/v1/messages/count_tokens", "/v1/messages/batches"} {
		if !IsAnthropicMessages(ProxyPath(path)) {
			t.Errorf("%q was not recognised as the Anthropic Messages route", path)
		}
	}
	for _, path := range []string{"/v1/chat/completions", "/v1/models", "/v1/messagesx"} {
		if IsAnthropicMessages(ProxyPath(path)) {
			t.Errorf("%q was wrongly recognised as the Anthropic Messages route", path)
		}
	}
}

// 转发推理请求，不转发对上游账号存储状态的访问。
func TestOnlyInferenceEndpointsAreRelayed(t *testing.T) {
	for _, allowed := range [][2]string{
		{"POST", "chat/completions"}, {"POST", "messages"}, {"POST", "messages/count_tokens"},
		{"POST", "responses"}, {"GET", "responses/resp_1"}, {"POST", "responses/compact"},
		{"POST", "images/generations"}, {"POST", "images/edits"}, {"POST", "embeddings"},
		{"GET", "models/gpt-5"}, {"DELETE", "responses/resp_1"},
		{"GET", "responses/resp_1/input_items"}, {"POST", "responses/resp_1/cancel"},
	} {
		if !ProxyEndpointAllowed(allowed[0], allowed[1]) {
			t.Errorf("%s %s was refused", allowed[0], allowed[1])
		}
	}
	for _, refused := range [][2]string{
		{"GET", "files"}, {"POST", "files"}, {"DELETE", "files/file-1"}, {"POST", "batches"},
		{"GET", "fine_tuning/jobs"}, {"POST", "messages/batches"}, {"GET", "chat/completions"},
		{"POST", "audio/speech"}, {"POST", "vector_stores"}, {"POST", "chat//completions"},
		{"GET", "responses/../files"}, {"DELETE", "responses/../files/file-1"},
		{"GET", "models/%2e%2e/files"}, {"GET", "models/..\\files"},
		{"GET", "responses"}, {"POST", "responses/resp_1/unknown"},
		{"DELETE", "responses/resp_1/cancel"},
	} {
		if ProxyEndpointAllowed(refused[0], refused[1]) {
			t.Errorf("%s %s was relayed", refused[0], refused[1])
		}
	}
}
