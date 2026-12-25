package handlers

import (
	"encoding/json"
	"testing"
)

func modelTestPayloadModel(t *testing.T, requestKind, model string) string {
	t.Helper()
	_, payload, err := modelTestRequest(requestKind, model, "hello")
	if err != nil {
		t.Fatalf("modelTestRequest(%q, %q): %v", requestKind, model, err)
	}
	var decoded struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	return decoded.Model
}

// TestMessagesModelTestStripsContext1MSuffix 守住 Claude Code CLI 里 [1m] 的
// 语义：这个后缀是客户端侧的别名，会换成 context-1m beta 头，所以发往上游的
// model 字段不能带它。中转只列出不带后缀的 id：anyrouter 收到原样带后缀的 id，
// 回的是掩盖了真正原因的 503；对不带后缀的，则要求带上这个 beta。
func TestMessagesModelTestStripsContext1MSuffix(t *testing.T) {
	for _, model := range []string{"claude-fable-5[1m]", "claude-fable-5[1M]"} {
		if got := modelTestPayloadModel(t, "messages", model); got != "claude-fable-5" {
			t.Errorf("messages model for %q = %q, want %q", model, got, "claude-fable-5")
		}
	}
	if got := modelTestPayloadModel(t, "messages", "claude-fable-5"); got != "claude-fable-5" {
		t.Errorf("plain model rewritten to %q", got)
	}
}

// TestNonMessagesModelTestKeepsModelVerbatim 把别名处理限制在定义它的协议内：
// 其他类型的请求原样透传所填的 id。
func TestNonMessagesModelTestKeepsModelVerbatim(t *testing.T) {
	for _, kind := range []string{"responses", "chat_completions"} {
		if got := modelTestPayloadModel(t, kind, "some-model[1m]"); got != "some-model[1m]" {
			t.Errorf("%s model = %q, want verbatim %q", kind, got, "some-model[1m]")
		}
	}
}

// TestClaudeCLIModelTestHeadersKeyBetaOnSuffixedInput 守住两者的配对：是否加 beta
// 看的是填写时的模型名，所以从载荷的模型里去掉后缀，不能连 context-1m 头也丢了。
func TestClaudeCLIModelTestHeadersKeyBetaOnSuffixedInput(t *testing.T) {
	headers := claudeCLIModelTestHeaders("claude-fable-5[1M]")
	if betas := headers["anthropic-beta"]; !containsBeta(betas, "context-1m-2025-08-07") {
		t.Errorf("anthropic-beta %q missing context-1m-2025-08-07", betas)
	}
}

func containsBeta(list, beta string) bool {
	for start := 0; start < len(list); {
		end := start
		for end < len(list) && list[end] != ',' {
			end++
		}
		if list[start:end] == beta {
			return true
		}
		start = end + 1
	}
	return false
}
