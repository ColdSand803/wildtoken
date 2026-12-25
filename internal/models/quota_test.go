package models

import (
	"strings"
	"testing"
)

func TestParseQuotaExpressionAcceptsTheFormsOperatorsType(t *testing.T) {
	for _, testCase := range []struct {
		input string
		want  int64
	}{
		{"1000", 1000},
		{"1K", 1_000},
		{"1000K", 1_000_000},
		{"100M", 100_000_000},
		{"1B", 1_000_000_000},
		{"1T", 1_000_000_000_000},
		// 粘贴进来的内容常是小写，首尾带空格。
		{"100m", 100_000_000},
		{"  50M  ", 50_000_000},
		// 上限是个约数，所以接受小数。
		{"1.5M", 1_500_000},
		{"2.5K", 2_500},
	} {
		limit, err := ParseQuotaExpression(testCase.input)
		if err != nil {
			t.Errorf("ParseQuotaExpression(%q) failed: %v", testCase.input, err)
			continue
		}
		if limit == nil || *limit != testCase.want {
			t.Errorf("ParseQuotaExpression(%q) = %v, want %d", testCase.input, limit, testCase.want)
		}
	}
}

func TestAnEmptyQuotaMeansUnlimited(t *testing.T) {
	// 清空控制台的输入框必须是去掉上限，不是设成零。
	for _, input := range []string{"", "   "} {
		limit, err := ParseQuotaExpression(input)
		if err != nil {
			t.Errorf("ParseQuotaExpression(%q) failed: %v", input, err)
		}
		if limit != nil {
			t.Errorf("ParseQuotaExpression(%q) = %d, want unlimited", input, *limit)
		}
	}
}

func TestParseQuotaExpressionRejectsWhatCannotBeAQuota(t *testing.T) {
	for _, input := range []string{
		"abc",
		"M",        // 只有单位，没有数量
		"100X",     // 未知单位
		"-5M",      // 负数
		"1e9",      // 科学计数法不是给管理员用的写法
		"100 M",    // 中间允许空格的话，笔误会当成两个值通过
		"0",        // 会挡住所有请求
		"0.0001K",  // 舍入后为零
		"9999999T", // 超出可存储的范围
	} {
		if limit, err := ParseQuotaExpression(input); err == nil {
			t.Errorf("ParseQuotaExpression(%q) = %v, want an error", input, limit)
		}
	}
}

func TestFormatQuotaRoundTripsTheShortestExactForm(t *testing.T) {
	for _, testCase := range []struct {
		limit int64
		want  string
	}{
		{1_000, "1K"},
		{1_000_000, "1M"},
		{100_000_000, "100M"},
		{1_000_000_000, "1B"},
		{1_000_000_000_000, "1T"},
		{1_500_000, "1.5M"},
		{2_500, "2.5K"},
		// 既不是整数倍，也不是一位小数能表示的，所以显示准确数字；取近似值的话，
		// 解析不回原值。
		{1_234_567, "1234567"},
		{999, "999"},
	} {
		if got := FormatQuota(&testCase.limit); got != testCase.want {
			t.Errorf("FormatQuota(%d) = %q, want %q", testCase.limit, got, testCase.want)
		}
	}

	if got := FormatQuota(nil); got != "" {
		t.Errorf("FormatQuota(nil) = %q, want an empty string", got)
	}
}

func TestFormattedQuotaParsesBackToTheSameValue(t *testing.T) {
	// 控制台把 FormatQuota 的输出放在可编辑的输入框里，所以表单没动就保存，
	// 存储的上限不能变。
	for _, limit := range []int64{
		1, 999, 1_000, 2_500, 1_000_000, 1_500_000, 100_000_000,
		1_000_000_000, 1_234_567, 1_000_000_000_000,
	} {
		rendered := FormatQuota(&limit)
		parsed, err := ParseQuotaExpression(rendered)
		if err != nil {
			t.Errorf("FormatQuota(%d) = %q did not parse back: %v", limit, rendered, err)
			continue
		}
		if parsed == nil || *parsed != limit {
			t.Errorf("%d rendered as %q parsed back to %v", limit, rendered, parsed)
		}
	}
}

func TestQuotaStateReportsRemainingAndExhaustion(t *testing.T) {
	limit := int64(1_000_000)

	partial := NewQuotaState(400_000, &limit)
	if partial.RemainingTokens == nil || *partial.RemainingTokens != 600_000 {
		t.Errorf("remaining = %v, want 600000", partial.RemainingTokens)
	}
	if partial.Exhausted {
		t.Error("a token below its limit was reported as exhausted")
	}
	if partial.LimitExpression != "1M" {
		t.Errorf("limit expression = %q, want 1M", partial.LimitExpression)
	}

	// 正好用到上限就算用完，拒绝下一个请求。
	exact := NewQuotaState(1_000_000, &limit)
	if !exact.Exhausted {
		t.Error("a token at its limit was not reported as exhausted")
	}
	if exact.RemainingTokens == nil || *exact.RemainingTokens != 0 {
		t.Errorf("remaining = %v, want 0", exact.RemainingTokens)
	}

	// 最后一个请求可以超支，因为它的花费要等完成后才知道。剩余量最低为零，不会
	// 变成负数。
	over := NewQuotaState(1_200_000, &limit)
	if over.RemainingTokens == nil || *over.RemainingTokens != 0 {
		t.Errorf("remaining = %v, want it floored at 0", over.RemainingTokens)
	}
	if !over.Exhausted {
		t.Error("an overshot token was not reported as exhausted")
	}
}

func TestAnUnlimitedTokenReportsNoRemainingOrExhaustion(t *testing.T) {
	state := NewQuotaState(999_999_999, nil)
	if state.LimitTokens != nil || state.RemainingTokens != nil {
		t.Errorf("unlimited state carried a limit: %+v", state)
	}
	if state.Exhausted {
		t.Error("an unlimited token was reported as exhausted")
	}
	if state.LimitExpression != "" {
		t.Errorf("limit expression = %q, want empty", state.LimitExpression)
	}
	if state.UsedTokens != 999_999_999 {
		t.Errorf("used = %d, want it still reported", state.UsedTokens)
	}
}

func TestValidateBaseURLRejectsWhatTheProxyCannotDial(t *testing.T) {
	for _, value := range []string{
		"https://api.example.com",
		"https://api.example.com/v1",
		"http://127.0.0.1:11434",
		"http://192.168.1.10:8080/v1",
		"  https://api.example.com  ",
	} {
		if _, err := ValidateBaseURL(value); err != nil {
			t.Errorf("ValidateBaseURL(%q) = %v, want it accepted", value, err)
		}
	}

	// 自建模型服务是这个网关本来就要支持的用法，所以本机和内网地址特意不在这个
	// 列表里。
	for _, value := range []string{
		"",
		"   ",
		"api.example.com",
		"file:///etc/passwd",
		"ftp://api.example.com",
		"https://",
		"https://api.example.com?key=secret",
		"https://api.example.com#fragment",
	} {
		if _, err := ValidateBaseURL(value); err == nil {
			t.Errorf("ValidateBaseURL(%q) was accepted", value)
		}
	}

	// 存储的值去掉了首尾空白，控制台显示的就是实际要连的地址。
	normalized, err := ValidateBaseURL("  https://api.example.com/v1  ")
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	if normalized != "https://api.example.com/v1" {
		t.Errorf("normalized = %q, want the trimmed URL", normalized)
	}
}

func TestNameLengthIsMeasuredAfterTrimmingLikeStorageDoes(t *testing.T) {
	padding := strings.Repeat(" ", 40)

	// 存储层写入前会去掉首尾空白。以前判空时去了空白，旁边量长度时却没去，于是
	// 拒绝了靠空格撑过上限的名称，而存下来的名称根本没有那么长。
	token := APITokenIn{Name: padding + "caller" + padding, Enabled: true}
	if err := token.Validate(); err != nil {
		t.Errorf("a padded token name was refused: %v", err)
	}
	if token.Name != "caller" {
		t.Errorf("token name = %q, want it normalized to what gets stored", token.Name)
	}

	group := GroupIn{Name: padding + "team" + padding, Description: padding + "notes" + padding}
	if err := group.Validate(); err != nil {
		t.Errorf("a padded group name was refused: %v", err)
	}
	if group.Name != "team" || group.Description != "notes" {
		t.Errorf("group normalized to %q / %q", group.Name, group.Description)
	}

	// 真正超长的名称仍然拒绝。
	long := APITokenIn{Name: strings.Repeat("x", APITokenNameMaxChars+1), Enabled: true}
	if err := long.Validate(); err == nil {
		t.Error("a name past the limit was accepted")
	}

	// 只有空白的名称仍然算空。
	blank := APITokenIn{Name: padding, Enabled: true}
	if err := blank.Validate(); err == nil {
		t.Error("a whitespace-only name was accepted")
	}
}

// 8.2 × 1e6 的浮点结果是 8199999.999…；截断的话，上限会少一个 token，显示出来也
// 成了一长串数字。
func TestADecimalLimitIsRoundedNotTruncated(t *testing.T) {
	for expression, want := range map[string]int64{"8.2M": 8_200_000, "8.2B": 8_200_000_000} {
		limit, err := ParseQuotaExpression(expression)
		if err != nil || limit == nil || *limit != want {
			t.Errorf("%s = %v (%v), want %d", expression, limit, err, want)
		}
	}
}
