package proxy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/liguangsheng/wildtoken/internal/apperr"
	"github.com/liguangsheng/wildtoken/internal/models"
	"github.com/liguangsheng/wildtoken/internal/secret"
)

// HopByHopHeaders 是不能转发给上游的头。
var HopByHopHeaders = []string{
	"connection",
	"keep-alive",
	"transfer-encoding",
	"host",
	"content-length",
	"te",
	"trailer",
	"upgrade",
	"proxy-authorization",
	"proxy-authenticate",
	"x-wildtoken-upstream",
	// 调用方向网关声明的客户端。上游只看到 user-agent，那往往是某个主流
	// 客户端的，转发这个声明就会暴露实情。
	"x-real-client",
}

// DownstreamCredentialHeaders 可以由下游客户端带来，但绝不原样转发。
//
// 它们与 HopByHopHeaders 分开列，因为选中的渠道可以正当地为 Anthropic 上游注入
// 或覆盖 x-api-key。
var DownstreamCredentialHeaders = []string{"authorization", "x-api-key"}

// NonOverridableHeaders 带有传输语义，不能由渠道的覆盖配置控制。
// x-wildtoken-upstream 是内部路由元数据；x-real-client 是调用方告诉网关的，不是
// 告诉上游的。
var NonOverridableHeaders = []string{
	"connection",
	"keep-alive",
	"transfer-encoding",
	"host",
	"content-length",
	"te",
	"trailer",
	"upgrade",
	"proxy-authorization",
	"proxy-authenticate",
	"x-wildtoken-upstream",
	"x-real-client",
}

// ClientHeaderPlaceholderPrefix 是占位符的开头，渠道的头值用它表示复制某个下游
// 请求头。
const ClientHeaderPlaceholderPrefix = "{client_header:"

// LogRedactedHeaders 列出的头，值写进日志时一律脱敏。
var LogRedactedHeaders = secret.RedactedHeaders

// IsSensitiveHeaderName 判断一个头的值是否必须脱敏。
func IsSensitiveHeaderName(name string) bool {
	return secret.IsSensitiveHeaderName(name)
}

func containsFold(list []string, name string) bool {
	for _, entry := range list {
		if strings.EqualFold(entry, name) {
			return true
		}
	}
	return false
}

// parseClientHeaderPlaceholder 解析 `{client_header:name}` 形式的覆盖值。占位符
// 必须占满整个值；只占一部分算错误，不当作字面量。
func parseClientHeaderPlaceholder(value string) (source string, isPlaceholder bool, err error) {
	if rest, found := strings.CutPrefix(value, ClientHeaderPlaceholderPrefix); found {
		inner, closed := strings.CutSuffix(rest, "}")
		if !closed || inner == "" {
			return "", false, fmt.Errorf("placeholder must name a header")
		}
		return inner, true, nil
	}
	if strings.Contains(value, ClientHeaderPlaceholderPrefix) {
		return "", false, fmt.Errorf("placeholder must occupy the whole value")
	}
	return "", false, nil
}

// connectionNominatedHeaders 列出下游 Connection 头为本次请求声明为逐跳的字段。
func connectionNominatedHeaders(headers http.Header) map[string]bool {
	nominated := map[string]bool{}
	for _, value := range headers.Values("connection") {
		for _, name := range strings.Split(value, ",") {
			name = strings.ToLower(strings.TrimSpace(name))
			if name != "" {
				nominated[name] = true
			}
		}
	}
	return nominated
}

// validHeaderName 判断名称是否为合法的 HTTP 字段名。
//
// 逐个字符对照 RFC 9110 定义的 token 字符集检查。以前的检查是
// CanonicalMIMEHeaderKey(name) != ""，任何非空字符串都能通过，含有 "("、"," 等
// 字符的名称照样存下来；等到写出请求时，传输层整个拒绝，渠道的每个请求都失败，
// 报错里却看不出是名称的问题。
func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for index := range len(name) {
		if !isHeaderNameByte(name[index]) {
			return false
		}
	}
	return true
}

// isHeaderNameByte 按 RFC 9110 的 tchar 规则，判断 c 能否出现在字段名中。
func isHeaderNameByte(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	}
	return strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0
}

// validHeaderValue 拒绝能让调用方注入新字段的值。
func validHeaderValue(value string) bool {
	return !strings.ContainsAny(value, "\r\n\x00")
}

// ValidateHeaderOverrides 检查渠道的请求头覆盖表。保存、探测和每次转发之前都会
// 调用：旧规则下存进库的，用到时也要拦住。
func ValidateHeaderOverrides(overrides map[string]string) error {
	normalizedNames := map[string]bool{}

	for name, value := range overrides {
		normalized := strings.ToLower(name)
		if !validHeaderName(name) {
			return fmt.Errorf("invalid Header name: %s", name)
		}

		source, isPlaceholder, err := parseClientHeaderPlaceholder(value)
		switch {
		case err != nil:
			return fmt.Errorf(
				"invalid client Header placeholder for %s; it must occupy the whole value", name)
		case isPlaceholder:
			if !validHeaderName(source) {
				return fmt.Errorf("invalid client Header placeholder for %s: %s", name, source)
			}
			// 占位符不能把调用方的凭证复制到上游请求，也不能改写传输语义。
			if containsFold(DownstreamCredentialHeaders, source) {
				return fmt.Errorf(
					"client credential Header %s cannot be used in an override", source)
			}
			if containsFold(NonOverridableHeaders, source) {
				return fmt.Errorf("client Header %s cannot be used in an override", source)
			}
		default:
			if !validHeaderValue(value) {
				return fmt.Errorf("invalid value for Header %s", name)
			}
		}

		if containsFold(NonOverridableHeaders, normalized) {
			return fmt.Errorf("Header %s cannot be overridden", name)
		}
		if normalizedNames[normalized] {
			return fmt.Errorf("duplicate Header name with different casing: %s", name)
		}
		normalizedNames[normalized] = true
	}

	return nil
}

// ApplyHeaderOverrides 在最后应用配置的覆盖项，头名按 HTTP 的规则不区分大小写。
// 用户输入要由调用方校验后再保存。
func ApplyHeaderOverrides(headers map[string]string, overrides map[string]string,
	downstreamHeaders http.Header) {
	var nominated map[string]bool
	if downstreamHeaders != nil {
		nominated = connectionNominatedHeaders(downstreamHeaders)
	}

	for name, value := range overrides {
		// 网关从响应体文本读取用量，它的传输层又不解压：以前渠道要求 gzip 时，
		// 压缩的响应体原样到了客户端，Content-Encoding 却已去掉。
		if strings.EqualFold(name, "accept-encoding") {
			continue
		}

		source, isPlaceholder, err := parseClientHeaderPlaceholder(value)
		if err != nil {
			continue
		}

		resolved := value
		if isPlaceholder {
			// 下游 Connection 头点名的字段，对本次请求属于逐跳字段，不能复制。
			if nominated[strings.ToLower(source)] || downstreamHeaders == nil {
				continue
			}
			resolved = downstreamHeaders.Get(source)
			if strings.TrimSpace(resolved) == "" {
				continue
			}
		}
		headers[strings.ToLower(name)] = resolved
	}
}

// BuildForwardHeaders 滤掉逐跳字段，注入渠道的 Key，再合并渠道的额外请求头。
//
// 头名统一转成小写，网关因此不会发出只差大小写的重复键（例如同时有
// Authorization 和 authorization）。许多反向代理遇到重复键会拒绝请求，直接回
// 一个 HTTP 400 的 HTML 页面。
//
// 下游客户端的凭证有意丢弃；上游 Key 只注入一次，Messages 路径写进 x-api-key，
// 其余写进 authorization。
func BuildForwardHeaders(downstreamHeaders http.Header, upstream *models.UpstreamRow,
	path string) (map[string]string, error) {
	forwarded := map[string]string{}
	nominated := connectionNominatedHeaders(downstreamHeaders)

	for name, values := range downstreamHeaders {
		lowered := strings.ToLower(name)
		if containsFold(HopByHopHeaders, lowered) || nominated[lowered] {
			continue
		}
		// 客户端的凭证从不转发，下面换成所选渠道配置里的凭证。
		if containsFold(DownstreamCredentialHeaders, lowered) {
			continue
		}
		if len(values) > 0 {
			forwarded[lowered] = values[0]
		}
	}

	// 尽量让上游返回不压缩的响应，这样才能从响应体文本读取用量。
	forwarded["accept-encoding"] = "identity"

	isAnthropicMessages := models.IsAnthropicMessages(models.ProxyPath(path))

	if upstream.APIKey != nil && *upstream.APIKey != "" {
		key := *upstream.APIKey
		if isAnthropicMessages {
			forwarded["x-api-key"] = key
			// 受支持的 Anthropic Messages API 版本都用这个值。下面配置的额外
			// 请求头可以显式覆盖它。
			if _, exists := forwarded["anthropic-version"]; !exists {
				forwarded["anthropic-version"] = "2023-06-01"
			}
		} else {
			forwarded["authorization"] = "Bearer " + key
		}
	}

	// 额外请求头最后合并，才能覆盖前面的；键名同样规范化。
	extra := map[string]string{}
	if err := json.Unmarshal([]byte(upstream.ExtraHeaders), &extra); err != nil {
		return nil, apperr.Upstream(fmt.Sprintf(
			"channel %s has invalid Header override JSON: %v", upstream.Name, err))
	}
	if err := ValidateHeaderOverrides(extra); err != nil {
		return nil, apperr.Upstream(fmt.Sprintf(
			"channel %s has an invalid Header override: %v", upstream.Name, err))
	}
	ApplyHeaderOverrides(forwarded, extra, downstreamHeaders)

	// 下游 Connection 头已明确列为逐跳的字段，渠道的覆盖不能再加回来。
	for name := range nominated {
		delete(forwarded, name)
	}

	return forwarded, nil
}
