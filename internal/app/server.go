package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"

	"github.com/liguangsheng/wildtoken/internal/appstate"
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

const (
	// requestDrainTimeout 是退出时等待在途请求的时长。流式响应可能比它更久，
	// 所以在这之后往日志写入器排条目也必须安全。
	requestDrainTimeout = 15 * time.Second
	// logDrainTimeout 限制等待日志队列的时间，免得数据库不再响应时进程一直退不掉。
	logDrainTimeout = 30 * time.Second
	// readHeaderTimeout 限制调用方发送请求头可用的时间。
	readHeaderTimeout = 20 * time.Second
)

// ReadyInfo 给出服务开始监听后的实际端口和控制台地址。
type ReadyInfo struct {
	Port     uint16
	AdminURL string
}

// Server 持有一个正在监听的 WildToken 实例。
type Server struct {
	state      *appstate.State
	httpServer *http.Server
	listener   net.Listener
	logWriter  *proxy.LogWriter
	cancelJobs context.CancelFunc
	Ready      ReadyInfo
}

// New 加载配置、打开数据库、绑定监听端口。
//
// 它不接受请求，何时开始由调用方决定，托盘程序因此能先拿到实际端口。
func New(ctx context.Context) (*Server, error) {
	settings, err := config.Load()
	if err != nil {
		return nil, fmt.Errorf("load configuration: %w", err)
	}

	return NewWithSettings(ctx, settings)
}

// NewWithSettings 按已解析好的启动路径绑定一个实例。
func NewWithSettings(ctx context.Context, settings config.Settings) (*Server, error) {
	database, err := openDatabase(ctx, settings.Database)
	if err != nil {
		return nil, err
	}
	if err := db.Init(ctx, database); err != nil {
		database.Close()
		return nil, fmt.Errorf("initialize schema: %w", err)
	}
	if err := db.CheckAutoVacuum(ctx, database); err != nil {
		slog.Warn("could not read the SQLite auto-vacuum mode", "error", err)
	}
	if err := setUpSecrets(ctx, database, settings.Database); err != nil {
		database.Close()
		return nil, err
	}
	// 和管理员令牌一样，口令在启动之后不保留。
	settings.Database.EncryptionKey = ""

	credential, err := loadOrBootstrapAdminCredential(ctx, database, settings.Admin.Token,
		settings.Server.Host)
	if err != nil {
		database.Close()
		return nil, err
	}
	// 启动令牌只用于初始化，绝不保留下来当兜底凭证。
	settings.Admin.Token = ""

	throttle := authstate.NewThrottle()
	credentials, err := authstate.NewCredentials(credential, throttle)
	if err != nil {
		database.Close()
		return nil, err
	}

	runtimeMetrics := metrics.New()

	jobsCtx, cancelJobs := context.WithCancel(context.Background())
	quotas := quota.NewTracker()
	logWriter := proxy.NewLogWriter(jobsCtx, database, runtimeMetrics,
		settings.Logging.LogQueueCapacity, quotas)

	stopping := make(chan struct{})
	state := &appstate.State{
		DB:                  database,
		Settings:            settings,
		AutoWeight:          proxy.NewAutoWeightManager(),
		Runtime:             appstate.NewSettingsStore(appstate.LoadRuntimeSettings(ctx, database)),
		Credentials:         credentials,
		Throttle:            throttle,
		Metrics:             runtimeMetrics,
		LogWriter:           logWriter,
		ModelsCache:         appstate.NewModelsListCache(),
		Routing:             proxy.NewRoutingCache(),
		ActiveRequests:      proxy.NewActiveRegistry(),
		Keys:                proxy.NewKeyPicker(),
		TokenRateLimiter:    ratelimit.NewLimiter(),
		UpstreamRateLimiter: ratelimit.NewLimiter(),
		Quotas:              quotas,
		StartedAt:           time.Now(),
		Stopping:            stopping,
	}
	// 客户端每次请求都经运行时设置读取代理配置，控制台改动后新连接立即用上，
	// 不用重启。
	state.HTTPClient = newHTTPClient(state.Runtime.Get)
	state.Images = imagestore.New(settings.Images.Dir, func() bool {
		return state.Runtime.Get().ImageStorageMaxMB > 0
	})

	go proxy.RunCleanupLoop(jobsCtx, database, state.Runtime.Get, runtimeMetrics)
	go imagestore.RunCleanupLoop(jobsCtx, state.Images, func() int64 {
		return state.Runtime.Get().ImageStorageMaxMB << 20
	})
	go runBackupLoop(jobsCtx, database, settings.Backup)

	bindAddr := net.JoinHostPort(settings.Server.Host,
		fmt.Sprintf("%d", settings.Server.Port))
	listener, err := net.Listen("tcp", bindAddr)
	if err != nil {
		cancelJobs()
		logWriter.Close()
		database.Close()
		return nil, fmt.Errorf("bind %s: %w", bindAddr, err)
	}

	port := uint16(listener.Addr().(*net.TCPAddr).Port)
	server := &Server{
		state: state,
		httpServer: &http.Server{
			Handler: NewRouter(state),
			// 只设请求头的期限。以前有的连接打开后一点一点地吐请求行，想占多久
			// 就占多久，一直耗着一个 goroutine 和一个文件描述符。只限请求头，
			// 流式响应不受影响；换成 ReadTimeout 会限制长请求体，WriteTimeout
			// 则会把每个 SSE 响应截断。
			ReadHeaderTimeout: readHeaderTimeout,
		},
		listener:   listener,
		logWriter:  logWriter,
		cancelJobs: cancelJobs,
		Ready: ReadyInfo{
			Port:     port,
			AdminURL: AdminURLFromSettings(settings.Server.Host, port),
		},
	}
	var stopOnce sync.Once
	server.httpServer.RegisterOnShutdown(func() { stopOnce.Do(func() { close(stopping) }) })
	return server, nil
}

// Serve 接受连接直到 ctx 取消，然后优雅退出。
func (s *Server) Serve(ctx context.Context) error {
	slog.Info("WildToken starting", "address", s.listener.Addr().String())

	serveErr := make(chan error, 1)
	go func() {
		err := s.httpServer.Serve(s.listener)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		serveErr <- err
	}()

	select {
	case err := <-serveErr:
		s.shutdownResources()
		return err
	case <-ctx.Done():
	}

	slog.Info("shutdown signal received")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), requestDrainTimeout)
	defer cancel()
	err := s.httpServer.Shutdown(shutdownCtx)
	if errors.Is(err, context.DeadlineExceeded) {
		// 还在流式输出的响应会随进程退出而中断。这是等待上限在起作用，不是进程
		// 出错，所以不以非零状态退出。
		slog.Warn("in-flight requests outlived the shutdown drain", "waited", requestDrainTimeout)
		err = nil
	}
	s.shutdownResources()
	slog.Info("WildToken stopped")
	return err
}

// shutdownResources 先排空日志队列，再停后台任务，退出前刚处理完的请求仍能写进
// 数据库。
//
// 先排队列是有意的。以前先取消后台任务的 context，队列里的日志行都在已经结束的
// context 下写入，这个函数本该做的排空全部失败，日志行带的额度增量也一起丢了。
func (s *Server) shutdownResources() {
	drained := s.logWriter.CloseWithin(logDrainTimeout)
	s.cancelJobs()
	s.state.TokenRateLimiter.Close()
	s.state.UpstreamRateLimiter.Close()

	if !drained {
		// 写入器还在工作。此时关掉数据库，剩下的每一批都会报「数据库已关闭」，
		// 看不出真正的原因是退出流程不再等了。进程反正要退出，句柄随它释放。
		return
	}
	s.state.DB.Close()
}

// openDatabase 打开数据库，并应用服务依赖的 SQLite pragma。
func openDatabase(ctx context.Context, settings config.DatabaseSettings) (*sql.DB, error) {
	dsn, err := sqliteDSN(settings)
	if err != nil {
		return nil, err
	}
	databasePath, _, _ := strings.Cut(dsn, "?")
	restrictDatabaseFiles(databasePath)

	database, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	database.SetMaxOpenConns(max(settings.MaxConnections, 1))
	database.SetConnMaxIdleTime(time.Duration(settings.IdleTimeoutSeconds) * time.Second)

	if err := database.PingContext(ctx); err != nil {
		database.Close()
		return nil, fmt.Errorf("connect to database: %w", err)
	}
	return database, nil
}

// restrictDatabaseFiles 让数据库只有属主可读。里面有请求日志，还有加密保存的
// 全部凭证；以前权限交给 umask 决定，是 0644，本机任何用户都能读。新文件按
// 0600 创建，SQLite 新增的 journal 文件沿用主文件的权限；已经存在的则去掉组和
// 其他用户的权限。
func restrictDatabaseFiles(path string) {
	if path == "" || strings.HasPrefix(path, ":memory:") || strings.HasPrefix(path, "file:") {
		return
	}
	if file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600); err == nil {
		file.Close()
	}
	for _, name := range []string{path, path + "-wal", path + "-shm", path + "-journal"} {
		info, err := os.Stat(name)
		if err != nil || info.Mode().Perm()&0o077 == 0 {
			continue
		}
		if err := os.Chmod(name, info.Mode().Perm()&0o700); err != nil {
			slog.Warn("could not restrict database file permissions", "path", name, "error", err)
		}
	}
}

// sqliteDSN 把配置里 sqlx 风格的 URL 转成纯 Go 驱动需要的形式，pragma 一并作为
// 连接参数带过去。
func sqliteDSN(settings config.DatabaseSettings) (string, error) {
	raw := settings.URL
	raw = strings.TrimPrefix(raw, "sqlite://")
	raw = strings.TrimPrefix(raw, "sqlite:")
	if raw == "" {
		return "", errors.New("database url is empty")
	}

	path, query, _ := strings.Cut(raw, "?")
	values, err := url.ParseQuery(query)
	if err != nil {
		return "", fmt.Errorf("parse database url: %w", err)
	}
	// mode=rwc 是 sqlx 里「不存在则创建」的写法；驱动默认就是这样，而且在 file:
	// URI 之外会拒绝这个参数。
	values.Del("mode")

	// 只放连接级的设置。auto_vacuum 属于文件，由 db.Init 设一次。以前放在这里，
	// 连接池每新建一个连接都要开一次写事务，普通读取也得排队等写锁，长时间的
	// 写入占着锁时就报 SQLITE_BUSY 失败。
	pragmas := []string{
		"foreign_keys(1)",
		fmt.Sprintf("cache_size(-%d)", max(settings.SQLiteCacheSizeKiB, 256)),
		fmt.Sprintf("mmap_size(%d)", max(settings.SQLiteMmapSizeBytes, 0)),
		"busy_timeout(5000)",
	}
	for _, pragma := range pragmas {
		values.Add("_pragma", pragma)
	}
	// 在同一事务里先读后写的存储操作依赖它；延迟加锁会带来什么问题，见
	// db.SQLiteTxLock。
	values.Set("_txlock", db.SQLiteTxLock)

	return path + "?" + values.Encode(), nil
}

// maxUpstreamRedirects 限制渠道能让网关跳转多少次。
//
// 提供商迁移了接口，值得跟过去；链条比这更长，就是渠道在把网关引向配置之外的地方。
const maxUpstreamRedirects = 3

// guardRedirect 让渠道的凭证只发往原来的主机。
//
// 重定向到别的主机时，Go 会去掉 Authorization 和 Cookie，但不会去掉 x-api-key，
// 也不会去掉覆盖规则写进自定义请求头的凭证：以前重定向指到哪里，它们就跟到哪里。
// 降级到明文 HTTP 一律拒绝，否则请求的其余内容会以明文传输。
func guardRedirect(req, original *http.Request) error {
	if original.URL.Scheme == "https" && req.URL.Scheme != "https" {
		return fmt.Errorf("upstream redirected from https to %s", req.URL.Scheme)
	}
	if err := proxy.ValidateRelayRedirect(req, original); err != nil {
		return err
	}
	if req.URL.Host != original.URL.Host {
		for name := range req.Header {
			if proxy.IsSensitiveHeaderName(name) {
				req.Header.Del(name)
			}
		}
	}
	return nil
}

func newHTTPClient(runtime func() models.RuntimeSettings) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = 20
	// 流式响应必须随到随转给客户端，所以不让 transport 自己请求压缩，免得它缓冲。
	transport.DisableCompression = true
	// 是否走代理按请求读取，不在启动时固定，控制台改动后不用重启就生效。
	// transport 按代理区分池中的连接，来回切换不会复用另一种方式建立的连接。
	// 关闭时仍以环境变量为准，这是有这项设置之前 transport 就有的行为。
	transport.Proxy = func(req *http.Request) (*url.URL, error) {
		settings := runtime()
		if !settings.ProxyEnabled || strings.TrimSpace(settings.ProxyURL) == "" {
			return http.ProxyFromEnvironment(req)
		}
		return url.Parse(strings.TrimSpace(settings.ProxyURL))
	}
	// 不设 ResponseHeaderTimeout：所有渠道共用这个 transport，在这里设值等于给
	// 它们统一加上限。以前设成默认值，超时配得更长的渠道会提前中断，在调用方
	// 看来和渠道直接失败没有区别。等待响应头的时间已经按每次尝试限制，用的是
	// 渠道自己的超时。
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxUpstreamRedirects {
				return fmt.Errorf("upstream redirected more than %d times", maxUpstreamRedirects)
			}
			return guardRedirect(req, via[0])
		},
		// 真正的超时由每个请求的期限控制，因为流式响应超过客户端级上限是正常的。
		Timeout: 0,
	}
}

// loadOrBootstrapAdminCredential 确定本进程校验管理员用的凭证，并拒绝会把已知
// 默认值暴露到本机之外的配置。
func loadOrBootstrapAdminCredential(ctx context.Context, database *sql.DB,
	startupToken, bindHost string) (models.AdminCredential, error) {
	loopbackOnly := IsLoopbackBindHost(bindHost)

	credential, found, err := db.LoadAdminCredential(ctx, database)
	if err != nil {
		return models.AdminCredential{}, err
	}
	if found {
		usesKnownDefault := authstate.VerifyAdminToken(credential, "change-me")
		if usesKnownDefault && !loopbackOnly {
			return models.AdminCredential{}, errors.New(
				"refusing non-loopback startup with the legacy change-me admin credential; " +
					"start on localhost and rotate it first")
		}
		if usesKnownDefault {
			slog.Warn("the stored admin credential is still change-me; " +
				"rotate it before exposing WildToken beyond localhost")
		}
		return credential, nil
	}

	token := strings.TrimSpace(startupToken)
	if strings.EqualFold(token, "change-me") {
		if !loopbackOnly {
			return models.AdminCredential{}, errors.New(
				"a new database listening beyond localhost requires an explicit ADMIN_TOKEN")
		}
		slog.Warn("using the local-only bootstrap admin token change-me; " +
			"rotate it from the admin console")
	} else if _, err := models.ValidateAdminTokenValue(token); err != nil {
		return models.AdminCredential{}, err
	}

	hash, err := authstate.HashAdminToken(token)
	if err != nil {
		return models.AdminCredential{}, err
	}
	return db.BootstrapAdminCredential(ctx, database, hash)
}
