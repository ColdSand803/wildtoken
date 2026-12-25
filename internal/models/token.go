package models

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/liguangsheng/wildtoken/internal/ratelimit"
)

const (
	APITokenNameMaxChars        = 80
	APITokenDescriptionMaxChars = 200
	// APITokenMinBytes 不再要求自定义令牌至少 16 字节。低于这个长度时的警告和
	// 二次确认该由控制台负责，不在这里，而目前的控制台还没有实现。无状态的请求
	// 分不清管理员是看过警告后接受的，还是根本没看到警告；在服务端强制，要么把
	// 确认过的也拒掉，要么得加一个任何客户端都能设的「我确定」标志。这里只留下
	// 结构上就无效的情况：空的，或者太长。
	APITokenMinBytes = 1
	APITokenMaxBytes = 256

	// 令牌模型白名单的上限。
	APITokenAllowedModelsMax     = 500
	APITokenAllowedModelMaxChars = 200
)

// TimestampFormat 是 SQLite 的 `datetime('now')` 产生的格式，也是 `expires_at`
// 唯一的存储格式。它宽度固定、用零补齐，所以字典序就是时间顺序；中间件里的鉴权
// SQL 和令牌存储层的检查因此可以直接按字符串比较到期时间，结论总是一致。
const TimestampFormat = "2006-01-02 15:04:05"

const expiryFormatError = ErrString(
	"token expiry must be an RFC 3339 timestamp or 'YYYY-MM-DD HH:MM:SS' in UTC")

// UTCNowTimestamp 按存储的时间格式返回当前时间，用来和到期时间比较。
func UTCNowTimestamp() string {
	return time.Now().UTC().Format(TimestampFormat)
}

// NormalizeExpiresAt 把调用方给的到期时间转成存储用的 UTC 格式。
//
// 空白值表示永不过期，返回 nil，所以清空控制台的到期时间后，客户端发 `null`
// 还是 `""` 都一样。这里不判断结果是否已经过去：那取决于要写的是哪一行，由令牌
// 存储层负责。
func NormalizeExpiresAt(raw *string) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	value := strings.TrimSpace(*raw)
	if value == "" {
		return nil, nil
	}
	if parsed, err := time.Parse(time.RFC3339, value); err == nil {
		normalized := parsed.UTC().Format(TimestampFormat)
		return &normalized, nil
	}
	if parsed, err := time.Parse(TimestampFormat, value); err == nil {
		normalized := parsed.UTC().Format(TimestampFormat)
		return &normalized, nil
	}
	return nil, expiryFormatError
}

// APITokenRow 对应 `api_tokens` 表的一行。
type APITokenRow struct {
	ID           int64
	Name         string
	Description  string
	TokenPreview string
	// Token 是存储的明文；开始保留明文之前写入的行里为空。
	Token       string
	Enabled     int64
	ExpiresAt   *string
	CreatedAt   string
	UpdatedAt   string
	GroupID     int64
	UsedTokens  int64
	LimitTokens *int64
	RateLimit   *string
	// AllowedModels 是 JSON 数组字符串，不限制时为 "[]"。
	AllowedModels string
}

// APITokenIn 是创建令牌的载荷。Token 为 nil 表示自动生成一个。
type APITokenIn struct {
	Name        string  `json:"name"`
	Description string  `json:"description"`
	Token       *string `json:"token"`
	Enabled     bool    `json:"enabled"`
	// ExpiresAt 缺失、为 null 或空白，都表示令牌永不过期。
	ExpiresAt *string `json:"expires_at"`
	// GroupID 限定这个令牌能访问哪些渠道。缺失表示默认分组。
	GroupID *int64 `json:"group_id"`
	// LimitExpression 是 token 上限，例如 100M 或 1B。空白表示不限。
	LimitExpression string `json:"limit_expression"`
	// RateLimit 是限速表达式，例如 "100/m" 或 "1000/h"。空白表示不限速。
	RateLimit *string `json:"rate_limit"`
	// AllowedModels 限制这个令牌能请求哪些模型，空表示任意模型。末尾的 "*" 按
	// 前缀匹配："gpt-4*" 能匹配 "gpt-4o"。
	AllowedModels []string `json:"allowed_models"`
}

// APITokenUpdateIn 是整体替换，缺失 `expires_at` 会清掉到期时间，而不是保持
// 不变。控制台总会发送这个字段。
type APITokenUpdateIn struct {
	Name        string  `json:"name"`
	Description string  `json:"description"`
	ExpiresAt   *string `json:"expires_at"`
	GroupID     *int64  `json:"group_id"`
	// Token 替换凭证本身。和 ExpiresAt 不同，它不是整体替换：缺失、null 和空白
	// 都保留当前值。控制台每次保存都会把令牌原样发回；如果把空白理解成「抹掉」，
	// 就会留下一行谁都无法用来鉴权的记录。
	Token *string `json:"token"`
	// LimitExpression 是 token 上限，例如 100M 或 1B。空白表示不限。
	LimitExpression string `json:"limit_expression"`
	// RateLimit 是限速表达式，例如 "100/m" 或 "1000/h"。空白表示不限速。
	RateLimit *string `json:"rate_limit"`
	// AllowedModels 限制这个令牌能请求哪些模型，空表示任意模型。末尾的 "*" 按
	// 前缀匹配："gpt-4*" 能匹配 "gpt-4o"。
	AllowedModels []string `json:"allowed_models"`
	// Enabled 在编辑时一并启用或停用令牌，缺失则保持不变。控制台的编辑表单上有
	// 这个开关；以前没有这个字段，开关的改动丢了，保存却报告成功。
	Enabled *bool `json:"enabled"`
}

// tokenUpdateRequired 是整体替换的编辑必须给出值的字段。以前缺失的字段都会解码
// 成最宽松的设置（不限额度、任意模型、不限速、永不过期、默认分组），脚本给令牌
// 改个名，就解除了它的所有限制。expires_at 和 rate_limit 可以为 null，分别表示
// 永不过期和不限速。
var tokenUpdateRequired = []string{
	"name", "description", "expires_at", "group_id", "limit_expression",
	"rate_limit", "allowed_models",
}

// tokenUpdateOptional 可以不给：缺失 token 或 enabled 时保留当前值。
var tokenUpdateOptional = []string{"token", "enabled"}

// MissingTokenFields 列出令牌编辑里缺失的必填字段，以及 null 没有含义却发成
// null 的必填字段。
func MissingTokenFields(body map[string]json.RawMessage) []string {
	var missing []string
	for _, name := range tokenUpdateRequired {
		value, ok := body[name]
		nullable := name == "expires_at" || name == "rate_limit"
		if !ok || (!nullable && bytes.Equal(bytes.TrimSpace(value), []byte("null"))) {
			missing = append(missing, name)
		}
	}
	return missing
}

// RequestedToken 是要换上的值；这次编辑保留当前值时为 ""。
func (t *APITokenUpdateIn) RequestedToken() string {
	if t.Token == nil {
		return ""
	}
	return *t.Token
}

// NormalizeRateLimit 校验限速表达式，并去掉首尾空白。
//
// nil 或空白值表示不限速，返回 nil，与到期时间字段处理缺失的方式一致。解析结果
// 在这里就丢掉了：存储的是表达式本身，控制台才能原样显示管理员写的内容。
func NormalizeRateLimit(raw *string) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	value := strings.TrimSpace(*raw)
	if value == "" {
		return nil, nil
	}
	if _, err := ratelimit.ParseRateLimit(value); err != nil {
		return nil, ErrString("rate limit must look like 100/m, 1000/h or 50/10s")
	}
	return &value, nil
}

// NormalizeAllowedModels 去掉首尾空白，丢弃空白项和重复项（不分大小写）。
//
// "*" 只在末尾有意义；写在别处看着像通配符，匹配器却没有实现，所以直接拒绝，
// 免得悄悄地什么都匹配不到。
func NormalizeAllowedModels(raw []string) ([]string, error) {
	seen := map[string]bool{}
	out := []string{}
	for _, entry := range raw {
		trimmed := strings.TrimSpace(entry)
		if trimmed == "" {
			continue
		}
		if utf8.RuneCountInString(trimmed) > APITokenAllowedModelMaxChars {
			return nil, ErrString("allowed model names must be at most 200 characters")
		}
		if strings.ContainsFunc(trimmed, unicode.IsControl) {
			return nil, ErrString("allowed model names must not contain control characters")
		}
		if strings.Contains(strings.TrimSuffix(trimmed, "*"), "*") || trimmed == "*" {
			return nil, ErrString("\"*\" is only allowed at the end of a model name, after a prefix")
		}

		key := strings.ToLower(trimmed)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, trimmed)
	}
	if len(out) > APITokenAllowedModelsMax {
		return nil, ErrString("a token may list at most 500 allowed models")
	}
	return out, nil
}

// ModelAllowed 判断 model 是否在白名单内。空列表放行一切。匹配不分大小写，与
// 渠道路由一致。
//
//	["gpt-4o", "claude-*"]: "GPT-4o" 放行，"claude-sonnet-5" 放行，"o3" 拒绝
func ModelAllowed(allowed []string, model string) bool {
	if len(allowed) == 0 {
		return true
	}
	target := strings.ToLower(strings.TrimSpace(model))
	for _, entry := range allowed {
		pattern := strings.ToLower(entry)
		if prefix, ok := strings.CutSuffix(pattern, "*"); ok {
			if strings.HasPrefix(target, prefix) {
				return true
			}
			continue
		}
		if target == pattern {
			return true
		}
	}
	return false
}

// validateTokenMetadata 校验将要存储的名称和描述，并通过传入的指针写回去掉首尾
// 空白后的值。
//
// 存储层写入前会去掉首尾空白，所以必须检查去掉空白后的值，否则判断的和最终
// 入库的不是同一个字符串：以前判空时去了空白，旁边量长度时却没去，于是拒绝了靠
// 空格撑过上限的名称，而存下来的名称没有那么长。
func validateTokenMetadata(name, description *string) error {
	trimmedName := strings.TrimSpace(*name)
	if trimmedName == "" || utf8.RuneCountInString(trimmedName) > APITokenNameMaxChars {
		return ErrString("token name must be between 1 and 80 characters")
	}
	if strings.ContainsFunc(trimmedName, unicode.IsControl) {
		return ErrString("token name must not contain control characters")
	}

	trimmedDescription := strings.TrimSpace(*description)
	if utf8.RuneCountInString(trimmedDescription) > APITokenDescriptionMaxChars {
		return ErrString("token description must be at most 200 characters")
	}
	if strings.ContainsFunc(trimmedDescription, unicode.IsControl) {
		return ErrString("token description must not contain control characters")
	}

	*name = trimmedName
	*description = trimmedDescription
	return nil
}

func isASCIIGraphic(value string) bool {
	for i := 0; i < len(value); i++ {
		if value[i] <= 0x20 || value[i] >= 0x7f {
			return false
		}
	}
	return true
}

// validateTokenValue 校验管理员提供的凭证。创建和编辑共用它，创建接口拒绝的值就
// 不能借更新混进来。
func validateTokenValue(token string) error {
	if len(token) < APITokenMinBytes || len(token) > APITokenMaxBytes {
		return ErrString("custom token must be between 1 and 256 bytes")
	}
	if !isASCIIGraphic(token) {
		return ErrString("custom token must contain only printable ASCII characters without spaces")
	}
	return nil
}

func (t *APITokenIn) Validate() error {
	if err := validateTokenMetadata(&t.Name, &t.Description); err != nil {
		return err
	}
	if _, err := t.NormalizedExpiresAt(); err != nil {
		return err
	}
	if _, err := t.ParsedLimit(); err != nil {
		return err
	}
	if _, err := t.NormalizedRateLimit(); err != nil {
		return err
	}
	if _, err := NormalizeAllowedModels(t.AllowedModels); err != nil {
		return err
	}
	if t.Token == nil {
		return nil
	}
	return validateTokenValue(*t.Token)
}

func (t *APITokenIn) NormalizedExpiresAt() (*string, error) {
	return NormalizeExpiresAt(t.ExpiresAt)
}

// ParsedLimit 把上限表达式解析成要存储的 token 数。
func (t *APITokenIn) ParsedLimit() (*int64, error) {
	return ParseQuotaExpression(t.LimitExpression)
}

// NormalizedRateLimit 校验要存储的限速表达式。
func (t *APITokenIn) NormalizedRateLimit() (*string, error) {
	return NormalizeRateLimit(t.RateLimit)
}

func (t *APITokenUpdateIn) Validate() error {
	if err := validateTokenMetadata(&t.Name, &t.Description); err != nil {
		return err
	}
	if _, err := t.NormalizedExpiresAt(); err != nil {
		return err
	}
	if _, err := t.ParsedLimit(); err != nil {
		return err
	}
	if _, err := t.NormalizedRateLimit(); err != nil {
		return err
	}
	if _, err := NormalizeAllowedModels(t.AllowedModels); err != nil {
		return err
	}
	// 令牌为空白表示不改动，所以不会走到取值规则这一步。
	if requested := t.RequestedToken(); requested != "" {
		return validateTokenValue(requested)
	}
	return nil
}

func (t *APITokenUpdateIn) NormalizedExpiresAt() (*string, error) {
	return NormalizeExpiresAt(t.ExpiresAt)
}

// ParsedLimit 把上限表达式解析成要存储的 token 数。
func (t *APITokenUpdateIn) ParsedLimit() (*int64, error) {
	return ParseQuotaExpression(t.LimitExpression)
}

// NormalizedRateLimit 校验要存储的限速表达式。
func (t *APITokenUpdateIn) NormalizedRateLimit() (*string, error) {
	return NormalizeRateLimit(t.RateLimit)
}

// APITokenOut 带有完整的令牌值，让控制台能把凭证交还给拥有它的管理员。
type APITokenOut struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	// Token 是明文；开始存储明文之前签发的令牌，这里是 ""，无法找回。它总会
	// 序列化，从不为 null，客户端只看这一个字段就行，不用区分缺失和空。
	Token        string     `json:"token"`
	TokenPreview string     `json:"token_preview"`
	Enabled      bool       `json:"enabled"`
	ExpiresAt    *string    `json:"expires_at"`
	CreatedAt    string     `json:"created_at"`
	UpdatedAt    string     `json:"updated_at"`
	GroupID      int64      `json:"group_id"`
	GroupName    string     `json:"group_name"`
	Quota        QuotaState `json:"quota"`
	RateLimit    *string    `json:"rate_limit"`
	// AllowedModels 从不为 null；空表示任意模型。
	AllowedModels []string `json:"allowed_models"`
}

// APITokenCreatedOut 是创建接口的响应。
//
// 它带有完整令牌，APITokenOut 也带：控制台允许管理员随时把凭证再复制出来，所以
// token_plain 会存下来，列表和详情接口也返回它。这并不是只显示一次；要是这么
// 理解，就会低估明文令牌暴露在多少地方。
type APITokenCreatedOut struct {
	ID           int64      `json:"id"`
	Name         string     `json:"name"`
	Description  string     `json:"description"`
	Token        string     `json:"token"`
	TokenPreview string     `json:"token_preview"`
	Enabled      bool       `json:"enabled"`
	ExpiresAt    *string    `json:"expires_at"`
	CreatedAt    string     `json:"created_at"`
	UpdatedAt    string     `json:"updated_at"`
	GroupID      int64      `json:"group_id"`
	GroupName    string     `json:"group_name"`
	Quota        QuotaState `json:"quota"`
	RateLimit    *string    `json:"rate_limit"`
	// AllowedModels 从不为 null；空表示任意模型。
	AllowedModels []string `json:"allowed_models"`
}

// TokenEnabledIn 启用或停用令牌。
//
// 它仿照 UpstreamEnabledIn 另写一份，而不是直接复用，这样接口的约定就点明了操作
// 对象；字段用指针也是同样的原因：请求体 {} 不能理解成「停用这个凭证」。
type TokenEnabledIn struct {
	Enabled *bool `json:"enabled"`
}

// Value 返回请求要设的状态；请求体没有写明时返回错误。
func (t *TokenEnabledIn) Value() (bool, error) {
	if t.Enabled == nil {
		return false, ErrString("enabled is required")
	}
	return *t.Enabled, nil
}
