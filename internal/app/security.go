package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"regexp"
	"strings"
)

// policyTail 是控制台侧所有响应共用的那部分 Content-Security-Policy。策略收紧
// 的是脚本：管理员令牌放在 localStorage 里，这个源上的任何脚本都读得到。样式、
// 字体、图片和连接保持放开，因为控制台要加载 Google Fonts 和主题包，还要显示
// 上游放在任意地址的图片。
const policyTail = "object-src 'none'; base-uri 'self'; form-action 'self'; frame-ancestors 'none'"

// defaultPolicy 用于除 index.html 外的所有控制台侧响应，它们都不需要内联脚本。
const defaultPolicy = "script-src 'self'; " + policyTail

// inlineScript 匹配 script 元素，捕获其属性和内容。
var inlineScript = regexp.MustCompile(`(?is)<script([^>]*)>(.*?)</script>`)

// securityHeaders 限制浏览器能对响应做什么：运行哪些脚本、允许谁用 frame 嵌入、
// 能不能嗅探类型。处理函数自己设的策略会取代这里的，图片存储就换成了 "sandbox"。
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := w.Header()
		header.Set("content-security-policy", defaultPolicy)
		header.Set("x-content-type-options", "nosniff")
		header.Set("x-frame-options", "DENY")
		header.Set("referrer-policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}

// consolePolicy 是 index.html 的策略：本源的脚本，加上按哈希放行的页内脚本。
// 哈希按实际返回的字节计算，控制台重新构建后不用重启，也不用改这里。
//
// 浏览器先由解析器把 CRLF 转成 LF，再对脚本求哈希。这里对 CRLF 换行的检出也照此
// 计算，否则控制台跑不起来。
func consolePolicy(html []byte) string {
	sources := []string{"'self'"}
	for _, match := range inlineScript.FindAllSubmatch(html, -1) {
		if bytes.Contains(bytes.ToLower(match[1]), []byte("src=")) {
			continue
		}

		body := bytes.ReplaceAll(match[2], []byte("\r\n"), []byte("\n"))
		body = bytes.ReplaceAll(body, []byte("\r"), []byte("\n"))
		sum := sha256.Sum256(body)
		sources = append(sources, "'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+"'")
	}
	return "script-src " + strings.Join(sources, " ") + "; " + policyTail
}
