package models

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// QuotaMaxTokens 是可存储上限的最大值。SQLite 存的是 int64；比这更大的上限实际
// 上等于不限，却可能让下面的运算溢出。
const QuotaMaxTokens int64 = 1 << 62

// quotaUnits 把后缀对应到倍数。
//
// 倍数是 1000 的幂，不是 1024：token 上限是一个计数，管理员按十进制去想，1M
// 就是一百万个 token。
var quotaUnits = map[string]int64{
	"":  1,
	"K": 1_000,
	"M": 1_000_000,
	"B": 1_000_000_000,
	"T": 1_000_000_000_000,
}

// ParseQuotaExpression 解析 token 上限，例如 100M、1B、1000K 或 250000。
//
// 空值表示不限，返回 nil，所以在控制台清空这一栏是去掉上限，不是设成零。
func ParseQuotaExpression(raw string) (*int64, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return nil, nil
	}

	// 后缀不分大小写，100m 和 100M 都行，管理员实际就会这么填。
	upper := strings.ToUpper(value)
	unit := ""
	if last := upper[len(upper)-1]; last < '0' || last > '9' {
		unit = string(last)
		upper = upper[:len(upper)-1]
	}

	multiplier, ok := quotaUnits[unit]
	if !ok {
		return nil, ErrString("limit unit must be one of K, M, B, T")
	}
	if upper == "" {
		return nil, ErrString("limit must start with a number, for example 100M")
	}

	// 只允许数字和一个小数点。ParseFloat 还接受 1e9、+5、Inf 这些写法，没有
	// 管理员会拿它们表示 token 上限；中间若允许空格，"100 M" 会当成两个值通过。
	if !isPlainDecimal(upper) {
		return nil, ErrString("limit must be a number optionally followed by K, M, B or T")
	}

	// 接受 1.5M 这样的小数：上限本来就是个约数，拒绝它只会徒增麻烦。
	amount, err := strconv.ParseFloat(upper, 64)
	if err != nil {
		return nil, ErrString("limit must be a number optionally followed by K, M, B or T")
	}
	if amount < 0 {
		return nil, ErrString("limit must not be negative")
	}

	scaled := amount * float64(multiplier)
	if scaled > float64(QuotaMaxTokens) {
		return nil, ErrString("limit is too large")
	}
	// 四舍五入，不截断：8.2 × 1e6 算出来是 8199999.999…，直接转 int64 会存成
	// 8199999，显示出来也是这个数而不是 8.2M。舍入后为零的上限会挡住所有请求，
	// 管理员既然填了数字，就不会是这个意思。
	limit := int64(math.Round(scaled))
	if limit <= 0 {
		return nil, ErrString("limit must be at least 1 token")
	}
	return &limit, nil
}

// FormatQuota 把存储的上限还原成最短的精确写法，控制台显示的就是管理员当初填的
// 内容，而不是一长串数字。
//
// 不是单位整数倍的保留一位小数；这样仍会丢精度的，返回准确的数字。
func FormatQuota(limit *int64) string {
	if limit == nil {
		return ""
	}
	value := *limit

	for _, unit := range []struct {
		suffix     string
		multiplier int64
	}{
		{"T", 1_000_000_000_000},
		{"B", 1_000_000_000},
		{"M", 1_000_000},
		{"K", 1_000},
	} {
		if value < unit.multiplier {
			continue
		}
		if value%unit.multiplier == 0 {
			return strconv.FormatInt(value/unit.multiplier, 10) + unit.suffix
		}
		// 用一位小数表示，但必须精确。
		tenths := value * 10 / unit.multiplier
		if tenths*unit.multiplier == value*10 {
			return strconv.FormatFloat(float64(tenths)/10, 'f', -1, 64) + unit.suffix
		}
		break
	}
	return strconv.FormatInt(value, 10)
}

// QuotaState 是控制台为一个令牌显示的额度状态。
type QuotaState struct {
	// UsedTokens 是累计用量。它维护在令牌行上，不是从请求日志汇总来的，日志过了
	// 保留期也不受影响。
	UsedTokens int64 `json:"used_tokens"`
	// LimitTokens 在令牌不限额度时为 nil。
	LimitTokens *int64 `json:"limit_tokens"`
	// LimitExpression 是 LimitTokens 最短的精确写法。
	LimitExpression string `json:"limit_expression"`
	// RemainingTokens 在不限时为 nil；最后一个请求可以超支，这时记为零，不记负数。
	RemainingTokens *int64 `json:"remaining_tokens"`
	// Exhausted 表示是否拒绝后续请求。
	Exhausted bool `json:"exhausted"`
}

// NewQuotaState 由存储的计数推出要返回的状态。
func NewQuotaState(usedTokens int64, limitTokens *int64) QuotaState {
	state := QuotaState{
		UsedTokens:      usedTokens,
		LimitTokens:     limitTokens,
		LimitExpression: FormatQuota(limitTokens),
	}
	if limitTokens == nil {
		return state
	}

	remaining := *limitTokens - usedTokens
	if remaining < 0 {
		// 最后一个请求可以超支，因为请求的花费要等完成后才知道。剩余量报零，不
		// 报负数。
		remaining = 0
	}
	state.RemainingTokens = &remaining
	state.Exhausted = usedTokens >= *limitTokens
	return state
}

// QuotaExceededMessage 向下游调用方说明拒绝的原因。
func QuotaExceededMessage(usedTokens int64, limitTokens int64) string {
	return fmt.Sprintf("token quota exhausted: %s of %s tokens used",
		FormatQuota(&usedTokens), FormatQuota(&limitTokens))
}

// isPlainDecimal 判断字符串是否只由数字和至多一个小数点组成，token 上限只允许
// 这种写法。
func isPlainDecimal(value string) bool {
	seenPoint := false
	seenDigit := false
	for _, character := range value {
		switch {
		case character >= '0' && character <= '9':
			seenDigit = true
		case character == '.':
			if seenPoint {
				return false
			}
			seenPoint = true
		default:
			return false
		}
	}
	return seenDigit
}
