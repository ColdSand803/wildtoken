package ratelimit

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"time"
)

// RateLimit 是解析后的限速配置。
type RateLimit struct {
	Requests int64         // 允许的请求数
	Window   time.Duration // 时间窗口
}

var rateLimitPattern = regexp.MustCompile(`^(\d+)/(\d+)?([smhd])$`)

// ParseRateLimit 解析限速表达式，例如 "100/m"、"1000/h"、"50/10s"。支持的格式：
//   - 100/s → 每秒 100 个请求
//   - 100/m → 每分钟 100 个请求
//   - 1000/h → 每小时 1000 个请求
//   - 10000/d → 每天 10000 个请求
//   - 50/10s → 每 10 秒 50 个请求
//   - 200/5m → 每 5 分钟 200 个请求
func ParseRateLimit(expr string) (*RateLimit, error) {
	if expr == "" {
		return nil, nil
	}

	matches := rateLimitPattern.FindStringSubmatch(expr)
	if matches == nil {
		return nil, fmt.Errorf("invalid rate limit expression: %s (expected format: 100/m, 1000/h, 50/10s)", expr)
	}

	requests, err := strconv.ParseInt(matches[1], 10, 64)
	if err != nil || requests <= 0 {
		return nil, fmt.Errorf("invalid request count in rate limit: %s", matches[1])
	}

	multiplier := int64(1)
	if matches[2] != "" {
		multiplier, err = strconv.ParseInt(matches[2], 10, 64)
		if err != nil || multiplier <= 0 {
			return nil, fmt.Errorf("invalid time multiplier in rate limit: %s", matches[2])
		}
	}

	unit := matches[3]
	var baseWindow time.Duration
	switch unit {
	case "s":
		baseWindow = time.Second
	case "m":
		baseWindow = time.Minute
	case "h":
		baseWindow = time.Hour
	case "d":
		baseWindow = 24 * time.Hour
	default:
		return nil, fmt.Errorf("invalid time unit: %s (must be s, m, h, or d)", unit)
	}

	// 倍数过大会让窗口溢出成负数，于是所有请求都放行：1/106752d 曾经通过校验，
	// 却什么都没限制。
	if multiplier > math.MaxInt64/int64(baseWindow) {
		return nil, fmt.Errorf("rate limit window is too long: %s", expr)
	}

	return &RateLimit{
		Requests: requests,
		Window:   baseWindow * time.Duration(multiplier),
	}, nil
}
