package models

import (
	"bytes"
	"encoding/json"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

// UpstreamRow 对应 `upstreams` 表的一行。
type UpstreamRow struct {
	ID      int64
	Name    string
	BaseURL string
	// APIKey 是渠道第一个启用的 Key，从 upstream_keys 镜像而来，没有时为 nil。
	// 转发一次尝试时，会换成从启用的 Key 里选出的那一个。
	APIKey            *string
	ModelNames        string // JSON 数组字符串 "[]"
	ModelPrefixes     string // JSON 数组字符串 "[]"
	ModelMappings     string // JSON 对象字符串 "{}"
	EffortMappings    string // JSON 对象字符串 "{}"
	Priority          int32
	Weight            int64
	AutoWeightEnabled int64 // 0 或 1
	Enabled           int64 // 0 或 1
	// Archived 让渠道退出路由但不删除它；归档期间 enabled 强制为 0，就是因为它。
	Archived int64 // 0 或 1
	// 归档前 enabled 的值，没归档时为 NULL。取消归档会恢复它，原本就停用的渠道
	// 不会因此重新参与路由。
	ArchivedPrevEnabled *int64
	ExtraHeaders        string
	TimeoutSeconds      float64
	// RateLimit 是存储的限速表达式（"100/m"），不限速时为 nil。
	RateLimit *string
	CreatedAt string
	UpdatedAt string
	// KeyCount 和 EnabledKeyCount 是渠道的 Key 总数和其中启用的数量。
	KeyCount        int
	EnabledKeyCount int
}

// UpstreamKey 是渠道的一个 Key，已解密。
type UpstreamKey struct {
	ID         int64
	UpstreamID int64
	Name       string
	APIKey     string
	Enabled    bool
}

// UpstreamKeyIn 是创建或更新渠道时的一个 Key。ID 为 0 表示新增；ID 已存在而
// APIKey 为空，则保留存储的值。Enabled 缺失表示启用。
type UpstreamKeyIn struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	APIKey  string `json:"api_key"`
	Enabled *bool  `json:"enabled"`
}

// UpstreamKeyOut 描述一个 Key，不含它的值。CoolingSeconds 是上游拒绝它之后
// 剩余的冷却时间。
type UpstreamKeyOut struct {
	ID             int64  `json:"id"`
	Name           string `json:"name"`
	Enabled        bool   `json:"enabled"`
	CoolingSeconds int64  `json:"cooling_seconds,omitempty"`
}

// UpstreamCredentialOut 是应要求给出的一个 Key：读取接口从不返回 Key，管理员要
// 看时，控制台再单独请求。
type UpstreamCredentialOut struct {
	BaseURL string `json:"base_url"`
	APIKey  string `json:"api_key"`
	KeyID   int64  `json:"key_id"`
	KeyName string `json:"key_name"`
}

// UpstreamIn 是创建渠道的载荷。
type UpstreamIn struct {
	Name    string `json:"name"`
	BaseURL string `json:"base_url"`
	// Keys 整体替换渠道的 Key，没列出的会删除；缺失则保持原样。APIKey 是早先的
	// 单 Key 字段，只在 Keys 缺失时读取，作为第一个 Key。
	Keys          *[]UpstreamKeyIn  `json:"keys"`
	APIKey        *string           `json:"api_key"`
	ModelNames    []string          `json:"model_names"`
	ModelPrefixes []string          `json:"model_prefixes"`
	ModelMappings map[string]string `json:"model_mappings"`
	// EffortMappings 用小写的键改写请求明确指定的思考强度。请求没有指定时，取
	// "default" 的值，"*" 是它的别名。
	EffortMappings    map[string]string `json:"effort_mappings"`
	Priority          int32             `json:"priority"`
	Weight            int64             `json:"weight"`
	AutoWeightEnabled bool              `json:"auto_weight_enabled"`
	Enabled           bool              `json:"enabled"`
	ExtraHeaders      map[string]string `json:"extra_headers"`
	TimeoutSeconds    *float64          `json:"timeout_seconds"`
	RateLimit         *string           `json:"rate_limit"`
	// GroupIDs 是渠道服务的分组。一个都没选时退回默认分组，因为不属于任何分组的
	// 渠道谁都访问不到。
	GroupIDs []int64 `json:"group_ids"`
	// Archived 是写入时附带的归档状态，在同一个事务里生效。更新时为 nil 表示
	// 保持原样，新建时为 nil 表示不归档。撤销删除时用它重建已归档的渠道，中间
	// 不会出现未归档的状态。
	Archived *bool `json:"archived"`
}

// DefaultUpstreamIn 提供 JSON 缺少某个键时的默认值，与当初 serde 填的相同。
func DefaultUpstreamIn() UpstreamIn {
	return UpstreamIn{
		ModelNames:        []string{},
		ModelPrefixes:     []string{},
		ModelMappings:     map[string]string{},
		EffortMappings:    map[string]string{},
		Priority:          100,
		Weight:            100,
		AutoWeightEnabled: false,
		Enabled:           true,
		ExtraHeaders:      map[string]string{},
	}
}

const (
	// UpstreamNameMaxChars 限制渠道名称的长度，与令牌名称的上限相同。
	UpstreamNameMaxChars = 80
	// UpstreamMaxTimeoutSeconds 限制渠道的单次请求超时。
	//
	// 这个值要乘上一秒的纳秒数才得到 Duration，不检查的话会让 int64 溢出，得到
	// 负的时长：定时器立即触发，交给这个渠道的每个请求都会失败，而且报成上游
	// 超时，看不出其实是配置错误。
	UpstreamMaxTimeoutSeconds = 3600
)

// Validate 拒绝超出范围的权重（表结构也有同样的约束）、网关无法转发到的 Base
// URL，以及服务其他部分处理不了的名称或超时。
func (u *UpstreamIn) Validate() error {
	name := strings.TrimSpace(u.Name)
	if name == "" || utf8.RuneCountInString(name) > UpstreamNameMaxChars {
		return ErrString("channel name must be between 1 and 80 characters")
	}
	if strings.ContainsFunc(name, unicode.IsControl) {
		return ErrString("channel name must not contain control characters")
	}
	u.Name = name

	if u.Weight < 0 || u.Weight > 10000 {
		return ErrString("weight must be between 0 and 10000")
	}
	// 超时为 nil 表示用服务默认值；代理对存储的零也是这样理解，所以这里只限制正数。
	if u.TimeoutSeconds != nil {
		seconds := *u.TimeoutSeconds
		if seconds < 0 || seconds > UpstreamMaxTimeoutSeconds {
			return ErrString("timeout_seconds must be between 0 and 3600")
		}
	}
	normalized, err := ValidateBaseURL(u.BaseURL)
	if err != nil {
		return err
	}
	u.BaseURL = normalized
	if _, err := u.NormalizedRateLimit(); err != nil {
		return err
	}
	if err := u.normalizeEffortMappings(); err != nil {
		return err
	}
	return nil
}

const (
	// EffortMappingMaxEntries 限制一个渠道能存多少条思考强度改写。任何提供商
	// 接受的强度都只有几种，表再大就是填错了，不是正常配置。
	EffortMappingMaxEntries = 32
	// EffortValueMaxChars 限制思考强度改写每一侧的长度。
	EffortValueMaxChars = 32
)

// normalizeEffortMappings 去掉思考强度改写表里的首尾空白，并把键转成小写，请求
// 里写 "MAX" 也能匹配写成 "max" 的条目。
//
// 值保留原来的大小写：它会原样发给上游，而提供商确实接受大小写混写的强度名。
func (u *UpstreamIn) normalizeEffortMappings() error {
	if len(u.EffortMappings) == 0 {
		return nil
	}
	if len(u.EffortMappings) > EffortMappingMaxEntries {
		return ErrString("effort_mappings must have at most 32 entries")
	}

	normalized := make(map[string]string, len(u.EffortMappings))
	for from, to := range u.EffortMappings {
		key := strings.ToLower(strings.TrimSpace(from))
		value := strings.TrimSpace(to)
		// 有一侧为空就丢掉，不拒绝：控制台每次保存都会发送整张表，只填了一半的
		// 行不该妨碍表单其余部分保存。
		if key == "" || value == "" {
			continue
		}
		if utf8.RuneCountInString(key) > EffortValueMaxChars ||
			utf8.RuneCountInString(value) > EffortValueMaxChars {
			return ErrString("effort_mappings values must be at most 32 characters")
		}
		if strings.ContainsFunc(key, unicode.IsControl) ||
			strings.ContainsFunc(value, unicode.IsControl) {
			return ErrString("effort_mappings must not contain control characters")
		}
		if existing, present := normalized[key]; present && existing != value {
			return ErrString("effort_mappings has conflicting entries for " + key)
		}
		normalized[key] = value
	}
	u.EffortMappings = normalized
	return nil
}

// ValidateBaseURL 检查代理能否用渠道的 Base URL 构造请求，并返回去掉首尾空白的值。
//
// 以前没有这项检查，任何字符串都能存下来，再拼进请求 URL。管理员打错字，渠道
// 要到请求时才失败，报的是 URL 错误，而不是表单错误；协议也没有限制，代理不该
// 连接的也能填进来。
//
// 本机和内网地址是特意允许的：自建模型服务是这个网关本来就要支持的用法，拒绝
// 它们就没法这么用了，而换来的限制，有管理权限的人反正也能解除。
func ValidateBaseURL(raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", ErrString("base_url is required")
	}
	if len(value) > 2048 {
		return "", ErrString("base_url must be at most 2048 bytes")
	}

	parsed, err := url.Parse(value)
	if err != nil {
		return "", ErrString("base_url is not a valid URL: " + err.Error())
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", ErrString("base_url must start with http:// or https://")
	}
	if parsed.Host == "" {
		return "", ErrString("base_url must include a host, for example https://api.example.com/v1")
	}
	// 路径会接在它后面，这里若有查询串或片段，会落在请求 URL 的中间，而不是原来
	// 写的位置。
	if parsed.RawQuery != "" || parsed.ForceQuery {
		return "", ErrString("base_url must not carry a query string")
	}
	if parsed.Fragment != "" {
		return "", ErrString("base_url must not carry a fragment")
	}
	return value, nil
}

// NormalizedRateLimit 校验要存储的限速表达式。
func (u *UpstreamIn) NormalizedRateLimit() (*string, error) {
	return NormalizeRateLimit(u.RateLimit)
}

// Normalize 把 nil 集合换成空集合，调用方可以放心索引。
func (u *UpstreamIn) Normalize() {
	if u.ModelNames == nil {
		u.ModelNames = []string{}
	}
	if u.ModelPrefixes == nil {
		u.ModelPrefixes = []string{}
	}
	if u.ModelMappings == nil {
		u.ModelMappings = map[string]string{}
	}
	if u.EffortMappings == nil {
		u.EffortMappings = map[string]string{}
	}
	if u.ExtraHeaders == nil {
		u.ExtraHeaders = map[string]string{}
	}
	if u.GroupIDs == nil {
		u.GroupIDs = []int64{}
	}
}

// UpstreamUpdate 是整体替换的载荷；ClearAPIKey 删除渠道的全部 Key。
type UpstreamUpdate struct {
	UpstreamIn
	ClearAPIKey bool `json:"clear_api_key"`
}

// upstreamUpdateRequired 是整体替换的更新必须给出值的字段。以前缺失时按默认值
// 解码，漏掉 enabled 会重新启用已停用的渠道，漏掉 group_ids 会把它移到默认分组。
// rate_limit 可以为 null，表示不限速。
var upstreamUpdateRequired = []string{
	"name", "base_url", "model_names", "model_prefixes", "model_mappings",
	"effort_mappings", "priority", "weight", "auto_weight_enabled", "enabled",
	"extra_headers", "rate_limit", "group_ids",
}

// upstreamUpdateOptional 可以不给：Key、超时或归档状态缺失时保留存储的值，
// clear_api_key 默认为 false。
var upstreamUpdateOptional = []string{"keys", "api_key", "timeout_seconds", "clear_api_key", "archived"}

// MissingUpstreamFields 列出整体替换的更新里缺失或发成 null 的必填字段。
func MissingUpstreamFields(body map[string]json.RawMessage) []string {
	var missing []string
	for _, name := range upstreamUpdateRequired {
		value, ok := body[name]
		if !ok || (name != "rate_limit" && bytes.Equal(bytes.TrimSpace(value), []byte("null"))) {
			missing = append(missing, name)
		}
	}
	return missing
}

// UpstreamEnabledIn 启用或停用渠道。
//
// 字段用指针，是为了区分「没提到」和 false。以前是普通的 bool，请求体 {} 会解码
// 成 false 并停用渠道，键名拼错也一样；调用方的本意正好相反，却得不到任何提示。
// 只拒绝未知字段管不到 {}，因为它根本没有未知字段。
type UpstreamEnabledIn struct {
	Enabled *bool `json:"enabled"`
}

// UpstreamArchivedIn 让渠道退出路由，或把它放回来。
//
// 字段用指针的原因与 UpstreamEnabledIn 相同：否则空请求体会读成 false，把归档的
// 渠道误放回路由。
type UpstreamArchivedIn struct {
	Archived *bool `json:"archived"`
}

// Value 返回请求要设的状态；请求体没有写明时返回错误。
func (u *UpstreamArchivedIn) Value() (bool, error) {
	if u.Archived == nil {
		return false, ErrString("archived is required")
	}
	return *u.Archived, nil
}

// Value 返回请求要设的状态；请求体没有写明时返回错误。
func (u *UpstreamEnabledIn) Value() (bool, error) {
	if u.Enabled == nil {
		return false, ErrString("enabled is required")
	}
	return *u.Enabled, nil
}

// UpstreamPriorityIn 设置渠道的路由优先级。字段用指针的原因与
// UpstreamEnabledIn 相同。
type UpstreamPriorityIn struct {
	Priority *int32 `json:"priority"`
}

// Value 返回请求要设的优先级；请求体没有写明时返回错误。
func (u *UpstreamPriorityIn) Value() (int32, error) {
	if u.Priority == nil {
		return 0, ErrString("priority is required")
	}
	return *u.Priority, nil
}

// UpstreamOut 是渠道在列表里的形式，从不包含 Key。
type UpstreamOut struct {
	ID                int64             `json:"id"`
	Name              string            `json:"name"`
	BaseURL           string            `json:"base_url"`
	APIKeySet         bool              `json:"api_key_set"`
	KeyCount          int               `json:"key_count"`
	EnabledKeyCount   int               `json:"enabled_key_count"`
	ModelNames        []string          `json:"model_names"`
	ModelPrefixes     []string          `json:"model_prefixes"`
	ModelMappings     map[string]string `json:"model_mappings"`
	EffortMappings    map[string]string `json:"effort_mappings"`
	Priority          int32             `json:"priority"`
	Weight            int64             `json:"weight"`
	AutoWeightEnabled bool              `json:"auto_weight_enabled"`
	Enabled           bool              `json:"enabled"`
	// Archived 说明已归档的渠道为什么同时显示为停用：让渠道退出路由时会把它关掉。
	Archived                       bool              `json:"archived"`
	ExtraHeaders                   map[string]string `json:"extra_headers"`
	TimeoutSeconds                 float64           `json:"timeout_seconds"`
	RateLimit                      *string           `json:"rate_limit"`
	CreatedAt                      string            `json:"created_at"`
	UpdatedAt                      string            `json:"updated_at"`
	RuntimeHealthScore             int64             `json:"runtime_health_score"`
	EffectiveWeight                float64           `json:"effective_weight"`
	HealthRecoveryRemainingSeconds *int64            `json:"health_recovery_remaining_seconds,omitempty"`
	GroupIDs                       []int64           `json:"group_ids"`
	// EnabledBeforeArchive 是取消归档后恢复的值，只在归档期间才有。撤销删除和
	// 导出都会带上它，渠道还原后仍是原来的状态，而不是停用。
	EnabledBeforeArchive *bool `json:"enabled_before_archive,omitempty"`
}

// ExportUpstreamsRequest 是 /api/admin/upstreams/export 的请求载荷。
type ExportUpstreamsRequest struct {
	IDs            []int64 `json:"ids"`
	IncludeAPIKeys bool    `json:"include_api_keys"`
}

// ChannelExportKey 是导出文档里的一个 Key。
type ChannelExportKey struct {
	Name    string `json:"name"`
	APIKey  string `json:"api_key"`
	Enabled bool   `json:"enabled"`
}

// ChannelExportItem 是导出文档里的一个渠道。
type ChannelExportItem struct {
	Name    string `json:"name"`
	BaseURL string `json:"base_url"`
	// Keys 只在导出时要求带上才有。APIKey 是支持多 Key 之前的文档存放单个 Key
	// 的字段，导入时仍会读取。
	Keys              []ChannelExportKey `json:"keys,omitempty"`
	APIKey            *string            `json:"api_key,omitempty"`
	ModelNames        []string           `json:"model_names"`
	ModelPrefixes     []string           `json:"model_prefixes"`
	ModelMappings     map[string]string  `json:"model_mappings"`
	EffortMappings    map[string]string  `json:"effort_mappings,omitempty"`
	Priority          int32              `json:"priority"`
	Weight            int64              `json:"weight"`
	AutoWeightEnabled bool               `json:"auto_weight_enabled"`
	Enabled           bool               `json:"enabled"`
	ExtraHeaders      map[string]string  `json:"extra_headers"`
	TimeoutSeconds    *float64           `json:"timeout_seconds"`
	RateLimit         *string            `json:"rate_limit,omitempty"`
	GroupIDs          []int64            `json:"group_ids"`
	// GroupNames 是同一批分组的名称。不同实例的 id 不一样，所以导入时有名称就按
	// 名称绑定；GroupIDs 供旧文档使用。
	GroupNames []string `json:"group_names,omitempty"`
	// Archived 在旧文档里为 nil，导入时就不动已有渠道的归档状态。
	Archived *bool `json:"archived,omitempty"`
	// EnabledBeforeArchive 是取消归档后恢复的值。已归档渠道的 enabled 总是
	// false，以前没有这个字段，取消归档后渠道就成了停用状态。
	EnabledBeforeArchive *bool `json:"enabled_before_archive,omitempty"`
}

// UnmarshalJSON 以新建渠道的默认值为起点解析导入的渠道。以前从零值开始解码，缺
// 字段的文档会存成停用、权重 0、优先级 0 的渠道，模型列表为 null，控制台显示
// 不出来。超时缺失时保持 nil，渠道和新建时一样使用服务默认值。
func (c *ChannelExportItem) UnmarshalJSON(data []byte) error {
	type plain ChannelExportItem
	defaults := DefaultUpstreamIn()
	item := plain{
		ModelNames:        defaults.ModelNames,
		ModelPrefixes:     defaults.ModelPrefixes,
		ModelMappings:     defaults.ModelMappings,
		EffortMappings:    defaults.EffortMappings,
		Priority:          defaults.Priority,
		Weight:            defaults.Weight,
		AutoWeightEnabled: defaults.AutoWeightEnabled,
		Enabled:           defaults.Enabled,
		ExtraHeaders:      defaults.ExtraHeaders,
	}
	if err := json.Unmarshal(data, &item); err != nil {
		return err
	}
	*c = ChannelExportItem(item)
	return nil
}

// ExportUpstreamsResponse 是 /api/admin/upstreams/export 响应的外层结构。
type ExportUpstreamsResponse struct {
	Kind       string              `json:"kind"`
	Version    int                 `json:"version"`
	ExportedAt string              `json:"exported_at"`
	Channels   []ChannelExportItem `json:"channels"`
}

// ImportUpstreamsRequest 是 /api/admin/upstreams/import 的请求载荷。
type ImportUpstreamsRequest struct {
	Kind     string              `json:"kind"`
	Version  int                 `json:"version"`
	Channels []ChannelExportItem `json:"channels"`
	Mode     string              `json:"mode"` // "skip" 或 "overwrite"
}

// ImportResultItem 表示一个渠道的导入结果。
type ImportResultItem struct {
	Name    string  `json:"name"`
	Action  string  `json:"action"` // "created", "updated", "skipped", "failed"
	Message *string `json:"message,omitempty"`
}

// ImportUpstreamsResponse 是 /api/admin/upstreams/import 的响应体。
type ImportUpstreamsResponse struct {
	Created int                `json:"created"`
	Updated int                `json:"updated"`
	Skipped int                `json:"skipped"`
	Failed  int                `json:"failed"`
	Items   []ImportResultItem `json:"items"`
}

// UpstreamDetailOut 是控制台编辑表单读取的单个渠道视图。它列出渠道各个 Key 的
// 名称和状态，从不包含值：只有明确索取时，才通过凭证接口给出一个。
type UpstreamDetailOut struct {
	ID                             int64             `json:"id"`
	Name                           string            `json:"name"`
	BaseURL                        string            `json:"base_url"`
	Keys                           []UpstreamKeyOut  `json:"keys"`
	APIKeySet                      bool              `json:"api_key_set"`
	ModelNames                     []string          `json:"model_names"`
	ModelPrefixes                  []string          `json:"model_prefixes"`
	ModelMappings                  map[string]string `json:"model_mappings"`
	EffortMappings                 map[string]string `json:"effort_mappings"`
	Priority                       int32             `json:"priority"`
	Weight                         int64             `json:"weight"`
	AutoWeightEnabled              bool              `json:"auto_weight_enabled"`
	Enabled                        bool              `json:"enabled"`
	ExtraHeaders                   map[string]string `json:"extra_headers"`
	TimeoutSeconds                 float64           `json:"timeout_seconds"`
	RateLimit                      *string           `json:"rate_limit"`
	CreatedAt                      string            `json:"created_at"`
	UpdatedAt                      string            `json:"updated_at"`
	RuntimeHealthScore             int64             `json:"runtime_health_score"`
	EffectiveWeight                float64           `json:"effective_weight"`
	HealthRecoveryRemainingSeconds *int64            `json:"health_recovery_remaining_seconds,omitempty"`
	GroupIDs                       []int64           `json:"group_ids"`
	// Archived 让编辑表单能提示归档期间无法更改 enabled；撤销删除时用它和
	// EnabledBeforeArchive 重建渠道。
	Archived             bool  `json:"archived"`
	EnabledBeforeArchive *bool `json:"enabled_before_archive,omitempty"`
}
