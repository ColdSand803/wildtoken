package models

import "strings"

// ProxyPath 是下游 URL 里指明端点的部分，去掉了 /v1 前缀和首尾的斜杠，例如
// "chat/completions"。
//
// 凡是取决于访问哪个端点的判断，都从这里得出。以前各处自行推导，/v1//messages
// 同时有了两种读法：chi 不规整路径，调用方可以发来这种写法，鉴权中间件和转发
// 代码对它是不是 Anthropic 路由就得出了不同结论。
//
// 前缀按整段匹配，/v1beta/... 这样的路径会保留第一段，不会只剩 "beta/..."。
func ProxyPath(urlPath string) string {
	trimmed := strings.Trim(urlPath, "/")
	if trimmed == "v1" {
		return ""
	}
	if rest, found := strings.CutPrefix(trimmed, "v1/"); found {
		trimmed = rest
	}
	return strings.Trim(trimmed, "/")
}

// IsAnthropicMessages 判断代理路径是否指向 Anthropic Messages API。这个 API 用
// x-api-key 鉴权，错误格式也自成一套。
//
// messages/count_tokens 等子资源也算在内。以前只匹配 messages 本身，于是拒绝了
// Claude Code 在 count_tokens 上带的 x-api-key，还把渠道 Key 当成 Bearer 令牌
// 转发过去，而 Anthropic 不接受。
func IsAnthropicMessages(proxyPath string) bool {
	return proxyPath == "messages" || strings.HasPrefix(proxyPath, "messages/")
}

// ProxyEndpointAllowed 判断网关是否转发这个请求：只转发推理端点，管理上游账号
// 状态的一律不转发。
//
// 以前 /v1 下的所有路径都会放行。文件、批处理、微调任务之类属于上游账号，而账号
// 由所有令牌共用，网关也不知道它们归谁：任何令牌都能列出、下载、删除别的令牌
// 存的东西。语音合成不报告用量，在额度限制下等于免费。已存储的响应仍可按 id
// 访问，但只限创建它的令牌，见 ResponseRoute。
func ProxyEndpointAllowed(method, proxyPath string) bool {
	// URL.Path 已经解码过一次；剩下的转义符或反斜杠，到了下一层代理可能又有
	// 别的含义。
	if strings.ContainsAny(proxyPath, "%\\?#") {
		return false
	}
	segments := strings.Split(proxyPath, "/")
	for _, segment := range segments {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
	}
	switch {
	case proxyPath == "responses" || proxyPath == "responses/compact":
		return method == "POST"
	case segments[0] == "responses":
		if len(segments) == 2 {
			return method == "GET" || method == "DELETE"
		}
		return len(segments) == 3 &&
			(method == "GET" && segments[2] == "input_items" ||
				method == "POST" && segments[2] == "cancel")
	case method == "GET" && strings.HasPrefix(proxyPath, "models/"):
		return true
	case method != "POST":
		return false
	}
	switch proxyPath {
	case "chat/completions", "completions", "embeddings", "moderations",
		"messages", "messages/count_tokens",
		"images/generations", "images/edits", "images/variations":
		return true
	}
	return false
}
