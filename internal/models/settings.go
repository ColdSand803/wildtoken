package models

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"unicode/utf8"
)

// ModelTestRequest 是控制台发起的一次推理测试。
//
// Protocol 指定按哪种协议格式构造请求。它是固定的几个取值，不是存下来的模板，
// 因为每个值对应的请求结构和请求头，网关本来就会生成。
type ModelTestRequest struct {
	Model            string `json:"model"`
	Protocol         string `json:"protocol"`
	PromptTemplateID int64  `json:"prompt_template_id"`
	Prompt           string `json:"prompt"`
	// KeyID 指定要测试的 Key，停用的也可以；0 表示第一个启用的。
	KeyID int64 `json:"key_id"`
}

func (r *ModelTestRequest) Validate() error {
	if strings.TrimSpace(r.Model) == "" || len(r.Model) > 500 {
		return ErrString("model must be between 1 and 500 bytes")
	}
	switch r.Protocol {
	case "responses", "chat_completions", "messages":
	default:
		return ErrString("protocol must be responses, chat_completions, or messages")
	}
	// 手写了提示词就不需要模板；以前仍然要求选模板，模板全部删除后就没法测试了。
	if strings.TrimSpace(r.Prompt) == "" && r.PromptTemplateID < 1 {
		return ErrString("prompt_template_id must be positive when prompt is empty")
	}
	if len(r.Prompt) > 20000 {
		return ErrString("prompt must be at most 20000 bytes")
	}
	return nil
}

// DebugRequest 是调试页发起的一个请求：手工编辑的请求体，原样经渠道发出。
//
// Model 用来生成协议请求头和日志行。它和请求体里的 model 字段分开，因为两者可以
// 有意不同："opus[1m]" 会带上 1M beta 请求头，请求体里则是不带后缀的 id。
type DebugRequest struct {
	Protocol string          `json:"protocol"`
	Model    string          `json:"model"`
	Body     json.RawMessage `json:"body"`
}

// debugBodyMaxBytes 限制手工编辑的请求体大小。比模型测试的提示词上限宽得多，
// 系统提示词和工具定义都放得下。
const debugBodyMaxBytes = 1 << 20

func (r *DebugRequest) Validate() error {
	switch r.Protocol {
	case "responses", "chat_completions", "messages", "images":
	default:
		return ErrString("protocol must be responses, chat_completions, messages, or images")
	}
	if len(r.Model) > 500 {
		return ErrString("model must be at most 500 bytes")
	}
	if len(r.Body) > debugBodyMaxBytes {
		return ErrString("body must be at most 1 MiB")
	}
	// 每种协议都只收 JSON 对象。数组或裸字符串会一路发到上游，换回一个 400，
	// 看起来像是渠道的问题。
	if trimmed := bytes.TrimSpace(r.Body); len(trimmed) == 0 || trimmed[0] != '{' {
		return ErrString("body must be a JSON object")
	}
	return nil
}

type ModelTestPromptTemplate struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	Prompt    string `json:"prompt"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

type ModelTestPromptTemplateIn struct {
	Name   string `json:"name"`
	Prompt string `json:"prompt"`
}

func (t *ModelTestPromptTemplateIn) Validate() error {
	if strings.TrimSpace(t.Name) == "" || utf8.RuneCountInString(t.Name) > 80 {
		return ErrString("prompt template name must be between 1 and 80 characters")
	}
	if strings.TrimSpace(t.Prompt) == "" || len(t.Prompt) > 20000 {
		return ErrString("prompt template prompt must be between 1 and 20000 bytes")
	}
	return nil
}

// AdminCredential 包含 Argon2id 快照和它所属的凭证版本。
type AdminCredential struct {
	CredentialHash    string
	CredentialVersion int64
}

type AdminTokenRotateIn struct {
	Confirm bool   `json:"confirm"`
	Token   string `json:"token"`
}

func (r *AdminTokenRotateIn) ValidatedToken() (string, error) {
	return validateAdminTokenValue(r.Token, AdminTokenRotateMinLen)
}

// AdminTokenMinLen 是首次初始化时管理员令牌的最短长度。
//
// 限速约束的是猜令牌的速度；令牌足够长，猜得再快也没用。已有凭证不受影响：只有
// 初始化用它，轮换用 AdminTokenRotateMinLen。
const AdminTokenMinLen = 24

// AdminTokenRotateMinLen 是在控制台自选令牌时的最短长度。轮换要先通过当前凭证，
// 所以长短由管理员自己决定；初始化时的值可能没人把关，不能放这么宽。
const AdminTokenRotateMinLen = 8

// ValidateAdminTokenValue 在令牌强度足够时返回去掉首尾空白的令牌。
func ValidateAdminTokenValue(value string) (string, error) {
	return validateAdminTokenValue(value, AdminTokenMinLen)
}

func validateAdminTokenValue(value string, minLen int) (string, error) {
	token := strings.TrimSpace(value)
	if len(token) < minLen || len(token) > 256 {
		return "", ErrString(fmt.Sprintf("admin token must be between %d and 256 bytes", minLen))
	}
	if !isASCIIGraphic(token) {
		return "", ErrString("admin token must contain only printable ASCII characters without spaces")
	}
	if strings.EqualFold(token, "change-me") {
		return "", ErrString("admin token must not use the known change-me placeholder")
	}
	return token, nil
}

type RuntimeLogSettingsSummary struct {
	LogBodyKeepCount int64 `json:"log_body_keep_count"`
	LogRetentionDays int64 `json:"log_retention_days"`
	LogBodyMaxBytes  int64 `json:"log_body_max_bytes"`
	Revision         int64 `json:"revision"`
}

type RuntimeCleanupMetricsOut struct {
	Active                  bool    `json:"active"`
	RunsTotal               uint64  `json:"runs_total"`
	ErrorsTotal             uint64  `json:"errors_total"`
	RowsClearedTotal        uint64  `json:"rows_cleared_total"`
	BatchesTotal            uint64  `json:"batches_total"`
	CurrentRowsCleared      uint64  `json:"current_rows_cleared"`
	CurrentBatches          uint64  `json:"current_batches"`
	LastStartedUnixSeconds  *int64  `json:"last_started_unix_seconds,omitempty"`
	LastFinishedUnixSeconds *int64  `json:"last_finished_unix_seconds,omitempty"`
	LastDurationMs          *uint64 `json:"last_duration_ms,omitempty"`
	LastRowsCleared         uint64  `json:"last_rows_cleared"`
}

type RuntimeMetricsOut struct {
	ActiveSSEStreams          uint64                   `json:"active_sse_streams"`
	SSECompletedTotal         uint64                   `json:"sse_completed_total"`
	SSEClientDisconnectsTotal uint64                   `json:"sse_client_disconnects_total"`
	SSERecentDisconnects10m   uint64                   `json:"sse_recent_disconnects_10m"`
	SSEUpstreamErrorsTotal    uint64                   `json:"sse_upstream_errors_total"`
	LogQueueDepth             uint64                   `json:"log_queue_depth"`
	LogWrittenTotal           uint64                   `json:"log_written_total"`
	LogWriteBatchesTotal      uint64                   `json:"log_write_batches_total"`
	LogDroppedTotal           uint64                   `json:"log_dropped_total"`
	LogWriteFailuresTotal     uint64                   `json:"log_write_failures_total"`
	SlowDBOperationsTotal     uint64                   `json:"slow_db_operations_total"`
	Cleanup                   RuntimeCleanupMetricsOut `json:"cleanup"`
}

type SystemInfoOut struct {
	Service                       string                    `json:"service"`
	Version                       string                    `json:"version"`
	DefaultUpstreamTimeoutSeconds float64                   `json:"default_upstream_timeout_seconds"`
	UptimeSeconds                 uint64                    `json:"uptime_seconds"`
	CurrentServerTime             string                    `json:"current_server_time"`
	DatabaseOK                    bool                      `json:"database_ok"`
	DatabaseAllocatedBytes        *int64                    `json:"database_allocated_bytes,omitempty"`
	TotalLogCount                 int64                     `json:"total_log_count"`
	LogCount24h                   int64                     `json:"log_count_24h"`
	EnabledUpstreamCount          int64                     `json:"enabled_upstream_count"`
	TotalUpstreamCount            int64                     `json:"total_upstream_count"`
	RecentOneMinuteLogCount       int64                     `json:"recent_one_minute_log_count"`
	RuntimeLogSettings            RuntimeLogSettingsSummary `json:"runtime_log_settings"`
	RuntimeMetrics                RuntimeMetricsOut         `json:"runtime_metrics"`
}

const (
	DefaultLogBodyKeepCount                  int64 = 100
	DefaultLogRetentionDays                  int64 = 30
	DefaultLogBodyMaxBytes                   int64 = 200000
	DefaultMaxRetries                        int64 = 1
	DefaultSameUpstreamRetryIntervalMs       int64 = 1000
	DefaultAutoWeightFailurePenalty          int64 = 20
	DefaultAutoWeightSuccessIncrement        int64 = 5
	DefaultAutoWeightRecoveryIncrement       int64 = 10
	DefaultAutoWeightRecoveryIntervalSeconds int64 = 60
	// DefaultImageStorageMaxMB 是生成图片保存目录的默认容量上限。图片一般每张
	// 1–2 MiB，10 GiB 能放几千张。
	DefaultImageStorageMaxMB int64 = 10240
	// MaxImageStorageMaxMB 是 1 TiB：手误多打一位数字应当拒绝，不能悄悄让这个
	// 目录占满磁盘。
	MaxImageStorageMaxMB int64 = 1 << 20
	// MaxDashboardMultiplier 是显示倍率的上限；超过它就是手误，不是有意为之。
	MaxDashboardMultiplier float64 = 1000
	// MaxLogBodyKeepCount 限制最近多少条日志能保留正文。正文按去重后的块存储，
	// 重发的会话只多占新一轮的空间，窗口开大也负担得起。
	MaxLogBodyKeepCount int64 = 100000
	// MaxLogBodyMaxBytes 是 128 MiB，与代理能缓冲的最大响应一致。
	MaxLogBodyMaxBytes int64 = 128 << 20
)

// RuntimeSettings 是管理员可编辑的策略，存在 SQLite 里。
type RuntimeSettings struct {
	LogBodyKeepCount                  int64  `json:"log_body_keep_count"`
	LogRetentionDays                  int64  `json:"log_retention_days"`
	LogBodyMaxBytes                   int64  `json:"log_body_max_bytes"`
	MaxRetries                        int64  `json:"max_retries"`
	SameUpstreamRetryIntervalMs       int64  `json:"same_upstream_retry_interval_ms"`
	AutoWeightFailurePenalty          int64  `json:"auto_weight_failure_penalty"`
	AutoWeightSuccessIncrement        int64  `json:"auto_weight_success_increment"`
	AutoWeightRecoveryIncrement       int64  `json:"auto_weight_recovery_increment"`
	AutoWeightRecoveryIntervalSeconds int64  `json:"auto_weight_recovery_interval_seconds"`
	ProxyEnabled                      bool   `json:"proxy_enabled"`
	ProxyURL                          string `json:"proxy_url"`
	// DefaultUpstreamTimeoutSeconds 是兜底的超时，用于自己没设超时的渠道。零
	// 表示沿用启动配置，管理员没动过它，用的就是部署时设的值。
	DefaultUpstreamTimeoutSeconds int64 `json:"default_upstream_timeout_seconds"`
	// ImageStorageMaxMB 是图片保存目录的容量上限，超出后先删最旧的文件。设为零
	// 会停止保存并清空目录。
	ImageStorageMaxMB int64 `json:"image_storage_max_mb"`
	// DashboardMultiplier 是看板显示请求数和 token 数时乘的倍率。只影响显示，
	// 日志、额度和存储的累计值都不变。
	DashboardMultiplier float64 `json:"dashboard_multiplier"`
	Revision            int64   `json:"revision"`
	UpdatedAt           string  `json:"updated_at"`
	// DatabaseOverride 记录这些值来自 SQLite 而不是启动默认值。它本身不存进数据行。
	DatabaseOverride bool `json:"-"`
}

// DefaultRuntimeSettings 返回稳妥的启动策略。
func DefaultRuntimeSettings() RuntimeSettings {
	return RuntimeSettings{
		LogBodyKeepCount:                  DefaultLogBodyKeepCount,
		LogRetentionDays:                  DefaultLogRetentionDays,
		LogBodyMaxBytes:                   DefaultLogBodyMaxBytes,
		MaxRetries:                        DefaultMaxRetries,
		SameUpstreamRetryIntervalMs:       DefaultSameUpstreamRetryIntervalMs,
		AutoWeightFailurePenalty:          DefaultAutoWeightFailurePenalty,
		AutoWeightSuccessIncrement:        DefaultAutoWeightSuccessIncrement,
		AutoWeightRecoveryIncrement:       DefaultAutoWeightRecoveryIncrement,
		AutoWeightRecoveryIntervalSeconds: DefaultAutoWeightRecoveryIntervalSeconds,
		ProxyEnabled:                      false,
		ProxyURL:                          "",
		DefaultUpstreamTimeoutSeconds:     0,
		ImageStorageMaxMB:                 DefaultImageStorageMaxMB,
		DashboardMultiplier:               1,
		Revision:                          0,
		UpdatedAt:                         "",
		DatabaseOverride:                  false,
	}
}

func (s *RuntimeSettings) Validate() error {
	for _, check := range []struct {
		value    int64
		min, max int64
		message  string
	}{
		{s.LogBodyKeepCount, 1, MaxLogBodyKeepCount, "log_body_keep_count must be between 1 and 100000"},
		{s.LogRetentionDays, 1, 3650, "log_retention_days must be between 1 and 3650"},
		{s.LogBodyMaxBytes, 0, MaxLogBodyMaxBytes, "log_body_max_bytes must be between 0 and 134217728"},
		{s.MaxRetries, 0, 5, "max_retries must be between 0 and 5"},
		{s.SameUpstreamRetryIntervalMs, 0, 60000, "same_upstream_retry_interval_ms must be between 0 and 60000"},
		{s.AutoWeightFailurePenalty, 0, 100, "auto_weight_failure_penalty must be between 0 and 100"},
		{s.AutoWeightSuccessIncrement, 0, 100, "auto_weight_success_increment must be between 0 and 100"},
		{s.AutoWeightRecoveryIncrement, 0, 100, "auto_weight_recovery_increment must be between 0 and 100"},
		{s.AutoWeightRecoveryIntervalSeconds, 1, 3600, "auto_weight_recovery_interval_seconds must be between 1 and 3600"},
		// 0 表示沿用；设了值就必须是合理的转发超时。
		{s.DefaultUpstreamTimeoutSeconds, 0, 3600, "default_upstream_timeout_seconds must be between 0 and 3600"},
		{s.ImageStorageMaxMB, 0, MaxImageStorageMaxMB, "image_storage_max_mb must be between 0 and 1048576"},
	} {
		if check.value < check.min || check.value > check.max {
			return ErrString(check.message)
		}
	}
	// NaN 与上下界比较都不成立，所以要判断是否在允许范围内，而不是判断是否越界。
	if !(s.DashboardMultiplier > 0 && s.DashboardMultiplier <= MaxDashboardMultiplier) {
		return ErrString("dashboard_multiplier must be greater than 0 and at most 1000")
	}
	if err := validateProxyURL(s.ProxyURL, s.ProxyEnabled); err != nil {
		return err
	}
	return nil
}

// validateProxyURL 只在代理停用时接受空值，否则必须是带主机名的 http、https、
// socks5 或 socks5h 绝对 URL。
func validateProxyURL(value string, enabled bool) error {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		if enabled {
			return ErrString("proxy_url is required when proxy_enabled is true")
		}
		return nil
	}
	if len(trimmed) > 500 {
		return ErrString("proxy_url must be at most 500 bytes")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return ErrString("proxy_url must be a valid URL")
	}
	switch parsed.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return ErrString("proxy_url scheme must be http, https, socks5, or socks5h")
	}
	if parsed.Host == "" {
		return ErrString("proxy_url must include a host")
	}
	return nil
}

type RuntimeSettingsIn struct {
	LogBodyKeepCount                  int64   `json:"log_body_keep_count"`
	LogRetentionDays                  int64   `json:"log_retention_days"`
	LogBodyMaxBytes                   int64   `json:"log_body_max_bytes"`
	MaxRetries                        int64   `json:"max_retries"`
	SameUpstreamRetryIntervalMs       int64   `json:"same_upstream_retry_interval_ms"`
	AutoWeightFailurePenalty          int64   `json:"auto_weight_failure_penalty"`
	AutoWeightSuccessIncrement        int64   `json:"auto_weight_success_increment"`
	AutoWeightRecoveryIncrement       int64   `json:"auto_weight_recovery_increment"`
	AutoWeightRecoveryIntervalSeconds int64   `json:"auto_weight_recovery_interval_seconds"`
	ProxyEnabled                      bool    `json:"proxy_enabled"`
	ProxyURL                          string  `json:"proxy_url"`
	DefaultUpstreamTimeoutSeconds     int64   `json:"default_upstream_timeout_seconds"`
	ImageStorageMaxMB                 int64   `json:"image_storage_max_mb"`
	DashboardMultiplier               float64 `json:"dashboard_multiplier"`
	Revision                          int64   `json:"revision"`
}

func (in *RuntimeSettingsIn) Validate() error {
	if in.Revision < 1 {
		return ErrString("revision must be at least 1")
	}
	candidate := DefaultRuntimeSettings()
	candidate.LogBodyKeepCount = in.LogBodyKeepCount
	candidate.LogRetentionDays = in.LogRetentionDays
	candidate.LogBodyMaxBytes = in.LogBodyMaxBytes
	candidate.MaxRetries = in.MaxRetries
	candidate.SameUpstreamRetryIntervalMs = in.SameUpstreamRetryIntervalMs
	candidate.AutoWeightFailurePenalty = in.AutoWeightFailurePenalty
	candidate.AutoWeightSuccessIncrement = in.AutoWeightSuccessIncrement
	candidate.AutoWeightRecoveryIncrement = in.AutoWeightRecoveryIncrement
	candidate.AutoWeightRecoveryIntervalSeconds = in.AutoWeightRecoveryIntervalSeconds
	candidate.ProxyEnabled = in.ProxyEnabled
	candidate.ProxyURL = in.ProxyURL
	candidate.DefaultUpstreamTimeoutSeconds = in.DefaultUpstreamTimeoutSeconds
	candidate.ImageStorageMaxMB = in.ImageStorageMaxMB
	candidate.DashboardMultiplier = in.DashboardMultiplier
	return candidate.Validate()
}

type RuntimeSettingsOut struct {
	LogBodyKeepCount                  int64   `json:"log_body_keep_count"`
	LogRetentionDays                  int64   `json:"log_retention_days"`
	LogBodyMaxBytes                   int64   `json:"log_body_max_bytes"`
	MaxRetries                        int64   `json:"max_retries"`
	SameUpstreamRetryIntervalMs       int64   `json:"same_upstream_retry_interval_ms"`
	AutoWeightFailurePenalty          int64   `json:"auto_weight_failure_penalty"`
	AutoWeightSuccessIncrement        int64   `json:"auto_weight_success_increment"`
	AutoWeightRecoveryIncrement       int64   `json:"auto_weight_recovery_increment"`
	AutoWeightRecoveryIntervalSeconds int64   `json:"auto_weight_recovery_interval_seconds"`
	ProxyEnabled                      bool    `json:"proxy_enabled"`
	ProxyURL                          string  `json:"proxy_url"`
	DefaultUpstreamTimeoutSeconds     int64   `json:"default_upstream_timeout_seconds"`
	ImageStorageMaxMB                 int64   `json:"image_storage_max_mb"`
	DashboardMultiplier               float64 `json:"dashboard_multiplier"`
	Revision                          int64   `json:"revision"`
	UpdatedAt                         string  `json:"updated_at"`
	DatabaseOverride                  bool    `json:"database_override"`
}

func NewRuntimeSettingsOut(s *RuntimeSettings) RuntimeSettingsOut {
	return RuntimeSettingsOut{
		LogBodyKeepCount:                  s.LogBodyKeepCount,
		LogRetentionDays:                  s.LogRetentionDays,
		LogBodyMaxBytes:                   s.LogBodyMaxBytes,
		MaxRetries:                        s.MaxRetries,
		SameUpstreamRetryIntervalMs:       s.SameUpstreamRetryIntervalMs,
		AutoWeightFailurePenalty:          s.AutoWeightFailurePenalty,
		AutoWeightSuccessIncrement:        s.AutoWeightSuccessIncrement,
		AutoWeightRecoveryIncrement:       s.AutoWeightRecoveryIncrement,
		AutoWeightRecoveryIntervalSeconds: s.AutoWeightRecoveryIntervalSeconds,
		ProxyEnabled:                      s.ProxyEnabled,
		ProxyURL:                          s.ProxyURL,
		DefaultUpstreamTimeoutSeconds:     s.DefaultUpstreamTimeoutSeconds,
		ImageStorageMaxMB:                 s.ImageStorageMaxMB,
		DashboardMultiplier:               s.DashboardMultiplier,
		Revision:                          s.Revision,
		UpdatedAt:                         s.UpdatedAt,
		DatabaseOverride:                  s.DatabaseOverride,
	}
}
