package models

import (
	"encoding/json"
	"strings"
)

// RequestLogOut 是代理请求在列表里的形式。
type RequestLogOut struct {
	ID                  int64   `json:"id"`
	CreatedAt           string  `json:"created_at"`
	Method              string  `json:"method"`
	Path                string  `json:"path"`
	DownstreamTokenID   *int64  `json:"downstream_token_id"`
	DownstreamTokenName *string `json:"downstream_token_name"`
	// ClientIP 在加这一列之前写入的行里为 null。
	ClientIP   *string `json:"client_ip"`
	ClientType string  `json:"client_type"`
	// DeclaredClient 是调用方在 X-Real-Client 里声明的客户端；没有声明的，以及
	// 加这一列之前的行，为 null。
	DeclaredClient *string `json:"declared_client"`
	UpstreamID     *int64  `json:"upstream_id"`
	UpstreamName   *string `json:"upstream_name"`
	// UpstreamKeyID 和 UpstreamKeyName 指明请求用了渠道的哪个 Key；渠道没有
	// Key，或者是加这两个字段之前的行，则为 0 和 ""。
	UpstreamKeyID             int64   `json:"upstream_key_id"`
	UpstreamKeyName           string  `json:"upstream_key_name"`
	Model                     *string `json:"model"`
	RequestModel              *string `json:"request_model"`
	UpstreamModel             *string `json:"upstream_model"`
	ReasoningEffort           *string `json:"reasoning_effort"`
	UpstreamReasoningEffort   *string `json:"upstream_reasoning_effort"`
	ResponseReasoningEffort   *string `json:"response_reasoning_effort"`
	Stream                    int32   `json:"stream"`
	StatusCode                *int32  `json:"status_code"`
	PromptTokens              *int32  `json:"prompt_tokens"`
	CompletionTokens          *int32  `json:"completion_tokens"`
	TotalTokens               *int32  `json:"total_tokens"`
	PromptCachedTokens        *int32  `json:"prompt_cached_tokens"`
	CacheCreationTokens       *int32  `json:"cache_creation_tokens"`
	CompletionReasoningTokens *int32  `json:"completion_reasoning_tokens"`
	DurationMs                *int32  `json:"duration_ms"`
	FirstTokenMs              *int32  `json:"first_token_ms"`
	Error                     *string `json:"error"`
	// RequestID 由同一个下游请求的各行共用；不经代理路径的行，以及加这个字段
	// 之前的行，为 null。
	RequestID *int64 `json:"request_id"`
	// Retried 标记已由另一次尝试取代的失败尝试：请求不是以它告终的。
	Retried bool `json:"retried"`
}

// RequestLogDetailOut 摊平 RequestLogOut 的字段，再加上记录下来的载荷。
type RequestLogDetailOut struct {
	RequestLogOut
	// Attempts 是同一个请求的各行，从旧到新，包括这一行；只尝试过一次的请求没有
	// 这个字段。
	Attempts           []RequestLogOut `json:"attempts,omitempty"`
	DownstreamRequest  json.RawMessage `json:"downstream_request"`
	UpstreamRequest    json.RawMessage `json:"upstream_request"`
	UpstreamResponse   json.RawMessage `json:"upstream_response"`
	DownstreamResponse json.RawMessage `json:"downstream_response"`
}

// MarshalJSON 把内嵌的日志字段摊平，与各载荷放在同一层，和 serde 的
// `#[serde(flatten)]` 输出一致。
func (d RequestLogDetailOut) MarshalJSON() ([]byte, error) {
	base, err := json.Marshal(d.RequestLogOut)
	if err != nil {
		return nil, err
	}
	var merged map[string]json.RawMessage
	if err := json.Unmarshal(base, &merged); err != nil {
		return nil, err
	}
	for key, value := range map[string]json.RawMessage{
		"downstream_request":  d.DownstreamRequest,
		"upstream_request":    d.UpstreamRequest,
		"upstream_response":   d.UpstreamResponse,
		"downstream_response": d.DownstreamResponse,
	} {
		if value == nil {
			value = json.RawMessage("null")
		}
		merged[key] = value
	}
	return json.Marshal(merged)
}

type RequestLogCursorOut struct {
	CreatedAt string `json:"created_at"`
	ID        int64  `json:"id"`
}

// ActiveRequestOut 是网关仍在代理的请求，有了它，控制台不用等日志行写出来就能显示。
//
// 与 RequestLogOut 含义相同的字段沿用同样的名称，控制台格式化渠道、令牌、模型和
// 思考强度的代码两种结构都能读。这里缺的是请求结束后才有的东西：状态、用量和
// 耗时。耗时由 ElapsedMs 代替，它由服务端计算，浏览器时钟不准也能从正确的位置
// 接着计时。
//
// ResponseReasoningEffort 在这里没有对应字段，也是同样的原因：它要从响应里读，
// 而响应还没到。
type ActiveRequestOut struct {
	ID                  int64   `json:"id"`
	StartedAt           string  `json:"started_at"`
	ElapsedMs           int64   `json:"elapsed_ms"`
	Method              string  `json:"method"`
	Path                string  `json:"path"`
	DownstreamTokenID   *int64  `json:"downstream_token_id"`
	DownstreamTokenName *string `json:"downstream_token_name"`
	ClientIP            *string `json:"client_ip"`
	ClientType          string  `json:"client_type"`
	DeclaredClient      *string `json:"declared_client"`
	UpstreamID          *int64  `json:"upstream_id"`
	UpstreamName        *string `json:"upstream_name"`
	// UpstreamKeyID 和 UpstreamKeyName 指明当前这次尝试用的 Key，含义与
	// RequestLogOut 相同。
	UpstreamKeyID   int64   `json:"upstream_key_id"`
	UpstreamKeyName string  `json:"upstream_key_name"`
	Model           *string `json:"model"`
	RequestModel    *string `json:"request_model"`
	UpstreamModel   *string `json:"upstream_model"`
	// ReasoningEffort 是调用方要求的思考强度；UpstreamReasoningEffort 是渠道的
	// 思考强度映射改写后的值。上游请求准备好后，两者就都知道了。
	ReasoningEffort         *string `json:"reasoning_effort"`
	UpstreamReasoningEffort *string `json:"upstream_reasoning_effort"`
	// Attempt 是这个请求先后交给过多少个渠道，在路由选出第一个之前为零。
	Attempt int32 `json:"attempt"`
}

type RequestLogPage struct {
	Items   []RequestLogOut `json:"items"`
	HasMore bool            `json:"has_more"`
	// Active 只在最新一页才有：在途请求没有游标位置，不属于其他任何一页。
	Active []ActiveRequestOut `json:"active,omitempty"`
	// ActiveTotal 是全部在途请求的数量。Active 列表有条数上限，给不出这个数，
	// 所以并发量要从这里读。
	ActiveTotal int                  `json:"active_total"`
	RecentRPM   int64                `json:"recent_rpm"`
	RecentTPM   int64                `json:"recent_tpm"`
	NextCursor  *RequestLogCursorOut `json:"next_cursor,omitempty"`
}

type TokenUsageWindowOut struct {
	TotalTokens int64 `json:"total_tokens"`
	// PromptTokens 是窗口内输入（提示词）token 的总数。
	PromptTokens int64 `json:"prompt_tokens"`
	// PromptCachedTokens 是命中缓存、从缓存读取的输入 token 数。创建和写入
	// 缓存的 token 不算命中。
	PromptCachedTokens int64 `json:"prompt_cached_tokens"`
	// RequestCount 是记录了 token 总量的请求数，保留下来供 token 用量卡片的
	// 提示使用。
	RequestCount int64 `json:"request_count"`
	// AllRequestCount 是窗口内全部请求日志的条数，包括出错的和响应没带用量的。
	AllRequestCount int64 `json:"all_request_count"`
}

type TokenUsageStatsOut struct {
	Today      TokenUsageWindowOut `json:"today"`
	OneDay     TokenUsageWindowOut `json:"one_day"`
	SevenDays  TokenUsageWindowOut `json:"seven_days"`
	ThirtyDays TokenUsageWindowOut `json:"thirty_days"`
	AllTime    TokenUsageWindowOut `json:"all_time"`
	Range      string              `json:"range,omitempty"`
	RangeLabel string              `json:"range_label,omitempty"`
}

type RequestLogTopItemOut struct {
	Name  string `json:"name"`
	Count int64  `json:"count"`
	// ID 只在按 `upstream_id` 分组的渠道排行里有。
	ID *int64 `json:"id,omitempty"`
	// AvgDurationMs 和 ErrorRate 给按请求数的排行补上延迟和失败情况：除了调用
	// 频率，还能看出哪些模型慢、哪些容易失败。token 排行没有这两项。
	AvgDurationMs *float64 `json:"avg_duration_ms,omitempty"`
	ErrorRate     *float64 `json:"error_rate,omitempty"`
}

type RequestLogTopStatsOut struct {
	Window string `json:"window"`
	// Models 按请求数排行。为兼容 API，名称仍用 `models`。
	Models []RequestLogTopItemOut `json:"models"`
	// Channels 按请求数排行。为兼容 API，名称仍用 `channels`。
	Channels      []RequestLogTopItemOut `json:"channels"`
	ModelTokens   []RequestLogTopItemOut `json:"model_tokens"`
	ChannelTokens []RequestLogTopItemOut `json:"channel_tokens"`
}

type TestRequest struct {
	Path string `json:"path"`
	// KeyID 指定要测试的 Key，停用的也可以；0 表示第一个启用的。
	KeyID int64 `json:"key_id"`
}

// Validate 保证探测路径能接在 Base URL 后面。
//
// 路径直接拼在渠道的 Base URL 后面，这里若有查询串或片段，会落在请求中间，
// 而不是原来写的位置；ValidateBaseURL 在拼接的另一头拒绝它们，也是同样的原因。
// 拒绝点号路径段，是因为解析它们的是上游而不是本服务，请求会因此到达管理员没有
// 写明的路径。
func (t *TestRequest) Validate() error {
	path := strings.TrimSpace(t.Path)
	if path == "" {
		return nil
	}
	if len(path) > 512 {
		return ErrString("path must be at most 512 bytes")
	}
	if strings.ContainsAny(path, "?#") {
		return ErrString("path must not carry a query string or fragment")
	}
	if strings.ContainsFunc(path, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return ErrString("path must not contain control characters")
	}
	for segment := range strings.SplitSeq(path, "/") {
		if segment == "." || segment == ".." {
			return ErrString("path must not contain . or .. segments")
		}
	}
	t.Path = path
	return nil
}

// DefaultTestRequest 在没给路径时提供默认值 `/v1/models`。
func DefaultTestRequest() TestRequest {
	return TestRequest{Path: "/v1/models"}
}

type ModelListOut struct {
	Models []string `json:"models"`
}

type ModelFetchIn struct {
	BaseURL        string            `json:"base_url"`
	APIKey         *string           `json:"api_key"`
	ExtraHeaders   map[string]string `json:"extra_headers"`
	TimeoutSeconds *float64          `json:"timeout_seconds"`
	// UpstreamID 和 KeyID 在 APIKey 为空白时指明用哪个已保存的 Key 认证：编辑
	// 表单里，已保存的 Key 只显示名称。
	UpstreamID int64 `json:"upstream_id"`
	KeyID      int64 `json:"key_id"`
}
