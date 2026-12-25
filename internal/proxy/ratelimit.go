package proxy

import (
	"github.com/liguangsheng/wildtoken/internal/models"
	"github.com/liguangsheng/wildtoken/internal/ratelimit"
)

// UpstreamRateLimitAdmits 检查选中渠道的限速，放行时记下这次请求。
//
// 和令牌那边的检查一样，每个请求都解析一遍表达式。写入时已经校验过，这里解析
// 失败，说明有人绕过接口改了这一行。此时按不限速处理，不把渠道移出路由：这种
// 配置错误，哪个调用方都修不了。
func UpstreamRateLimitAdmits(limiter *ratelimit.Limiter, upstream *models.UpstreamRow) bool {
	if upstream.RateLimit == nil {
		return true
	}
	parsed, err := ratelimit.ParseRateLimit(*upstream.RateLimit)
	if err != nil {
		return true
	}
	return limiter.Check(upstream.ID, parsed)
}
