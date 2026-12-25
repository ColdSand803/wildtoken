// Package appstate 存放各处理函数共用的状态：配置、数据库、缓存、限速器和
// 计数器。把它们组装起来的是 internal/app。
package appstate

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/liguangsheng/wildtoken/internal/authstate"
	"github.com/liguangsheng/wildtoken/internal/config"
	"github.com/liguangsheng/wildtoken/internal/db"
	"github.com/liguangsheng/wildtoken/internal/imagestore"
	"github.com/liguangsheng/wildtoken/internal/metrics"
	"github.com/liguangsheng/wildtoken/internal/models"
	"github.com/liguangsheng/wildtoken/internal/proxy"
	"github.com/liguangsheng/wildtoken/internal/quota"
	"github.com/liguangsheng/wildtoken/internal/ratelimit"
)

// SettingsStore 保存管理员可改的运行策略。
//
// 每个转发的请求都要读它，只有控制台会写，所以读取用共享锁，返回的是副本，不
// 共享原值。
type SettingsStore struct {
	mu      sync.RWMutex
	current models.RuntimeSettings
}

func NewSettingsStore(initial models.RuntimeSettings) *SettingsStore {
	return &SettingsStore{current: initial}
}

func (s *SettingsStore) Get() models.RuntimeSettings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.current
}

func (s *SettingsStore) Set(settings models.RuntimeSettings) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.current = settings
}

// ModelsListCache 按分组缓存聚合后的 GET /v1/models 响应。
//
// 以分组为键，是因为令牌只能用到本组的渠道：共用一份的话，会列出调用方路由
// 不到的模型。
//
// 上游和分组有写操作时显式失效。并发未命中时可能重复加载同一个值，这是有意的，
// 也没有坏处。
//
// 加载途中碰上失效，读到的结果就不能再存，否则过时的列表会一直留到下次写操作。
// 有没有碰上，靠版本号判断。
type ModelsListCache struct {
	mu       sync.RWMutex
	byGroup  map[int64]json.RawMessage
	revision uint64
}

func NewModelsListCache() *ModelsListCache {
	return &ModelsListCache{byGroup: map[int64]json.RawMessage{}}
}

func (c *ModelsListCache) Get(groupID int64) json.RawMessage {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.byGroup[groupID]
}

// Revision 在加载前读取，存入时交还给 Set。
func (c *ModelsListCache) Revision() uint64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.revision
}

// Set 存入加载好的列表。revision 是开始加载时的版本号，之后缓存失效过就不存。
func (c *ModelsListCache) Set(groupID int64, value json.RawMessage, revision uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if revision != c.revision {
		return
	}
	c.byGroup[groupID] = value
}

// Invalidate 清掉所有分组的缓存，因为改一个渠道可能影响几个分组列出的模型。
func (c *ModelsListCache) Invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.revision++
	clear(c.byGroup)
}

// State 是每个处理函数都会拿到的共享应用状态。
type State struct {
	DB          *sql.DB
	HTTPClient  *http.Client
	Settings    config.Settings
	AutoWeight  *proxy.AutoWeightManager
	Runtime     *SettingsStore
	Credentials *authstate.Credentials
	Throttle    *authstate.Throttle
	Metrics     *metrics.Runtime
	LogWriter   *proxy.LogWriter
	ModelsCache *ModelsListCache
	Routing     *proxy.RoutingCache
	// ActiveRequests 记录此刻正在转发的请求。日志里查不到它们：请求结束后才有
	// 日志行。
	ActiveRequests *proxy.ActiveRegistry
	// Keys 轮换使用每个渠道的 Key，被拒绝的先冷却。
	Keys *proxy.KeyPicker
	// TokenRateLimiter 和 UpstreamRateLimiter 分别执行令牌和渠道的限速表达式。
	// 两者必须是各自独立的实例：窗口都以 int64 的 id 为键，共用一个实例的话，id
	// 相同的令牌和渠道会互相占用次数。
	TokenRateLimiter    *ratelimit.Limiter
	UpstreamRateLimiter *ratelimit.Limiter
	// Quotas 记录令牌已经占用、但库里累计值还没体现的用量，准入时据此把在途请求
	// 也算进去。
	Quotas *quota.Tracker
	// Images 从要记日志的响应里取出生成的图片，另存为文件。没配置目录时什么都不
	// 存，为 nil 时也一样。
	Images    *imagestore.Store
	StartedAt time.Time
	// Stopping 在关停开始时关闭。控制台实时日志这类自己不会结束的流，看到它关闭就
	// 返回；否则关停时等请求排空，会被它们一直拖到超时。为 nil 时永远不会关闭。
	Stopping <-chan struct{}
}

// EffectiveUpstreamTimeoutSeconds 是渠道没设超时时用的兜底值：管理员在运行时
// 设了值就用那个值，否则用启动配置。
func (s *State) EffectiveUpstreamTimeoutSeconds() float64 {
	if runtime := s.Runtime.Get(); runtime.DefaultUpstreamTimeoutSeconds > 0 {
		return float64(runtime.DefaultUpstreamTimeoutSeconds)
	}
	return s.Settings.Upstream.DefaultTimeoutSeconds
}

// ProxyDeps 组装转发一个请求所需的依赖。
func (s *State) ProxyDeps() proxy.Deps {
	return proxy.Deps{
		HTTPClient:     s.HTTPClient,
		AutoWeight:     s.AutoWeight,
		Metrics:        s.Metrics,
		LogWriter:      s.LogWriter,
		Images:         s.Images,
		DefaultTimeout: time.Duration(s.EffectiveUpstreamTimeoutSeconds() * float64(time.Second)),
	}
}

// AutoWeightPolicy 读取当前的健康策略。
func (s *State) AutoWeightPolicy() proxy.AutoWeightPolicy {
	settings := s.Runtime.Get()
	return proxy.NewAutoWeightPolicy(&settings)
}

// LoadRuntimeSettings 读取库里保存的策略，缺失或无效时退回安全的启动默认值。
func LoadRuntimeSettings(ctx context.Context, database *sql.DB) models.RuntimeSettings {
	settings, ok, err := db.LoadRuntimeSettings(ctx, database)
	switch {
	case err != nil:
		slog.Warn("could not load runtime_settings; using startup defaults", "error", err)
		return models.DefaultRuntimeSettings()
	case !ok:
		slog.Warn("runtime_settings row is missing; using startup defaults")
		return models.DefaultRuntimeSettings()
	}
	if err := settings.Validate(); err != nil {
		slog.Warn("runtime_settings contains invalid values; using startup defaults", "error", err)
		return models.DefaultRuntimeSettings()
	}
	settings.DatabaseOverride = true
	return settings
}
