package proxy

import (
	"encoding/json"
	"math"
	"strings"
	"unicode/utf8"
)

// estimateTextTokens 近似分词器：约四个 ASCII 字符算一个 token，其他字符每个算
// 一个。英文和中日韩文字比较接近，带重音的拉丁字母会偏高；算额度时，偏高更稳妥。
func estimateTextTokens(text string) int64 {
	var ascii, other int64
	for _, r := range text {
		if r < utf8.RuneSelf {
			ascii++
		} else {
			other++
		}
	}
	return (ascii+3)/4 + other
}

// estimateDeltaTokens 估算一个流事件新增文本的 token 数：内容、思考和工具调用
// 参数，按各协议的结构取。
func estimateDeltaTokens(payload jsonValue) int64 {
	var tokens int64
	add := func(value any) {
		if text, ok := value.(string); ok {
			tokens += estimateTextTokens(text)
		}
	}

	switch eventType, _ := payload["type"].(string); eventType {
	case "content_block_delta":
		delta := payload["delta"]
		add(valueAt(delta, "text"))
		add(valueAt(delta, "thinking"))
		add(valueAt(delta, "partial_json"))
	case "response.output_text.delta", "response.reasoning_text.delta",
		"response.reasoning_summary_text.delta", "response.function_call_arguments.delta",
		"response.custom_tool_call_input.delta":
		add(payload["delta"])
	}

	choices, _ := payload["choices"].([]any)
	for _, choice := range choices {
		delta := valueAt(choice, "delta")
		add(valueAt(delta, "content"))
		add(valueAt(delta, "reasoning_content"))
		add(valueAt(delta, "reasoning"))
		calls, _ := valueAt(delta, "tool_calls").([]any)
		for _, call := range calls {
			add(valueAt(call, "function", "name"))
			add(valueAt(call, "function", "arguments"))
		}
	}
	return tokens
}

// estimateRequestTokens 根据请求里的文本估算提示词的 token 数。内联数据不算，
// 包括 data: URL 和像 base64 那样没有空白的长串：图片按提供商的标准计费，不看
// 编码后的长度。
func estimateRequestTokens(body []byte) int64 {
	var request any
	if err := json.Unmarshal(body, &request); err != nil {
		return estimateTextTokens(string(body))
	}

	var tokens int64
	var walk func(value any)
	walk = func(value any) {
		switch typed := value.(type) {
		case string:
			if strings.HasPrefix(typed, "data:") ||
				(len(typed) > 1024 && !strings.ContainsAny(typed, " \n\t")) {
				return
			}
			tokens += estimateTextTokens(typed)
		case []any:
			for _, item := range typed {
				walk(item)
			}
		case map[string]any:
			for _, item := range typed {
				walk(item)
			}
		}
	}
	walk(request)
	return tokens
}

// clampTokens 把估算值收窄到日志列的类型。
func clampTokens(tokens int64) int32 {
	return int32(min(max(tokens, 0), math.MaxInt32))
}
