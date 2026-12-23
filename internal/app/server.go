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
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"

	"github.com/liguangsheng/wildtoken/internal/appstate"
	"github.com/liguangsheng/wildtoken/internal/authstate"
	"github.com/liguangsheng/wildtoken/internal/backup"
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
	// requestDrainTimeout is how long shutdown waits for in-flight requests. A
	// streaming answer can outlive it, which is why the log writer has to be
	// safe to schedule onto afterwards.
	requestDrainTimeout = 15 * time.Second
	// logDrainTimeout bounds the wait for the log queue, so a database that has
	// stopped answering cannot hold the process open indefinitely.
	logDrainTimeout = 30 * time.Second
	// readHeaderTimeout bounds how long a caller may take to send its request
	// headers.
	readHeaderTimeout = 20 * time.Second
)

// ReadyInfo reports the bound port and console URL once the server is listening.
type ReadyInfo struct {
	Port     uint16
	AdminURL string
}

// Server owns a listening WildToken instance.
type Server struct {
	state      *appstate.State
	httpServer *http.Server
	listener   net.Listener
	logWriter  *proxy.LogWriter
	cancelJobs context.CancelFunc
	Ready      ReadyInfo
}

// New loads configuration, opens the database, and binds the listener.
//
// It does not serve; the caller decides when to start accepting, so a tray can
// learn the bound port first.
func New(ctx context.Context) (*Server, error) {
	settings, err := config.Load()
	if err != nil {
		return nil, fmt.Errorf("load configuration: %w", err)
	}

	return NewWithSettings(ctx, settings)
}

// NewWithSettings binds an instance with already-resolved startup paths.
func NewWithSettings(ctx context.Context, settings config.Settings) (*Server, error) {
	// A staged restore is adopted here, before anything opens the database. This is
	// the only moment nothing holds the file: once the pool is open, replacing it
	// would leave the existing connections reading the database that was moved aside.
	databasePath, err := databaseFilePath(settings.Database)
	if err != nil {
		return nil, err
	}
	if err := adoptStagedRestore(databasePath); err != nil {
		return nil, err
	}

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
	// Like the admin token, the passphrase is not kept past startup.
	settings.Database.EncryptionKey = ""

	credential, err := loadOrBootstrapAdminCredential(ctx, database, settings.Admin.Token,
		settings.Server.Host)
	if err != nil {
		database.Close()
		return nil, err
	}
	// The startup token is bootstrap material only; it is never retained as a
	// fallback credential.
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
	// Series are collected whether or not the endpoint is exposed. Collecting only
	// when enabled would mean a freshly enabled endpoint reports zero traffic until
	// new requests arrive, which reads as an outage.
	scrapeMetrics := metrics.NewPrometheus()
	logWriter := proxy.NewLogWriter(jobsCtx, database, runtimeMetrics,
		settings.Logging.LogQueueCapacity, quotas, scrapeMetrics)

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
		Latency:             proxy.NewLatencyTracker(),
		ActiveRequests:      proxy.NewActiveRegistry(),
		Keys:                proxy.NewKeyPicker(),
		TokenRateLimiter:    ratelimit.NewLimiter(),
		UpstreamRateLimiter: ratelimit.NewLimiter(),
		Quotas:              quotas,
		Prometheus:          scrapeMetrics,
		ProbeRuns:           appstate.NewProbeRunState(),
		DatabasePath:        databasePath,
		StartedAt:           time.Now(),
		Stopping:            stopping,
	}
	// An open scrape endpoint is a real deployment when the listener is already
	// unreachable from outside, so it is allowed — but never silently. The endpoint
	// reports traffic volumes and channel health, which is not something to publish
	// by accident.
	if settings.Metrics.EnabledWithoutToken() {
		slog.Warn("the Prometheus /metrics endpoint is enabled without a token; " +
			"anything that can reach this port can read traffic volumes and channel health")
	}

	// The client reads the proxy setting through the runtime store on every
	// request, so a console edit applies to new connections without a restart.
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
			// Only the header deadline is set. A connection that opens and then
			// dribbles its request line held a goroutine and a descriptor for
			// as long as it liked; bounding the headers alone costs a streaming
			// response nothing, whereas ReadTimeout would cap a long request
			// body and WriteTimeout would cut every SSE answer short.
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

// Serve accepts connections until ctx is cancelled, then shuts down gracefully.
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
		// Answers still streaming are cut off by the exit. That is the drain's
		// bound working, not the process failing, so it does not exit non-zero.
		slog.Warn("in-flight requests outlived the shutdown drain", "waited", requestDrainTimeout)
		err = nil
	}
	s.shutdownResources()
	slog.Info("WildToken stopped")
	return err
}

// shutdownResources drains the log queue and then stops the background jobs, so
// requests served just before shutdown still reach the database.
//
// The queue is drained first on purpose. Cancelling the jobs context ahead of it
// left every queued row to be written under a context that was already done, so
// the drain this function exists for failed in full — taking the quota
// increments those rows carry with it.
func (s *Server) shutdownResources() {
	drained := s.logWriter.CloseWithin(logDrainTimeout)
	s.cancelJobs()
	s.state.TokenRateLimiter.Close()
	s.state.UpstreamRateLimiter.Close()

	if !drained {
		// The writer is still working. Closing the database under it would turn
		// every batch it has left into an error about a closed database, which
		// says nothing about the actual cause: that shutdown stopped waiting.
		// The process is exiting either way, so the handle goes with it.
		return
	}
	s.state.DB.Close()
}

// databaseFilePath is the plain filesystem path of the configured database.
//
// Derived from the same DSN conversion the pool uses rather than parsed separately,
// so the backup path and the service can never disagree about which file is the
// database.
func databaseFilePath(settings config.DatabaseSettings) (string, error) {
	dsn, err := sqliteDSN(settings)
	if err != nil {
		return "", err
	}
	path, _, _ := strings.Cut(dsn, "?")
	if path == "" {
		return "", errors.New("database url has no file path")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve database path: %w", err)
	}
	return absolute, nil
}

// adoptStagedRestore applies a restore staged by a previous run.
//
// Failures are fatal rather than logged: a staged restore the operator is waiting for
// must not be skipped in favour of quietly starting on the database it was meant to
// replace.
func adoptStagedRestore(databasePath string) error {
	paths := backup.PathsFor(databasePath)
	adopted, marker, err := backup.AdoptPending(paths)
	if err != nil {
		return fmt.Errorf("adopt staged database restore: %w", err)
	}
	if adopted {
		slog.Warn("database restored from a staged backup",
			"staged_at", marker.StagedAt, "source_app_version", marker.SourceAppVersion,
			"rollback", marker.RollbackPath)
	}
	return nil
}

// openDatabase applies the SQLite pragmas the service depends on.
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

// restrictDatabaseFiles keeps the database readable by its owner alone. It
// holds request logs and, sealed, every credential; left to the umask it was
// 0644, open to any local user. A new file is created 0600, and
// SQLite gives the journal files it adds the main file's mode; ones already
// there lose their group and world access.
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

// sqliteDSN converts the configured sqlx-style URL into the form the pure-Go
// driver expects, carrying the pragmas over as connection parameters.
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
	// mode=rwc is sqlx's spelling of "create if missing", which is the driver's
	// default, and it rejects the parameter outside a file: URI.
	values.Del("mode")

	// Settings of the connection only. auto_vacuum belongs to the file and
	// db.Init sets it once: here it opened a write transaction on every new
	// pooled connection, so a plain read queued for the write lock and failed
	// with SQLITE_BUSY while a long writer held it.
	pragmas := []string{
		"foreign_keys(1)",
		fmt.Sprintf("cache_size(-%d)", max(settings.SQLiteCacheSizeKiB, 256)),
		fmt.Sprintf("mmap_size(%d)", max(settings.SQLiteMmapSizeBytes, 0)),
		"busy_timeout(5000)",
	}
	for _, pragma := range pragmas {
		values.Add("_pragma", pragma)
	}
	// Stores that read and then write inside one transaction depend on this; see
	// db.SQLiteTxLock for what deferred locking does to them.
	values.Set("_txlock", db.SQLiteTxLock)

	return path + "?" + values.Encode(), nil
}

// maxUpstreamRedirects bounds how far a channel may forward the gateway.
//
// A provider that moved an endpoint is worth following; a chain longer than this
// is a channel leading the gateway somewhere it was not configured to go.
const maxUpstreamRedirects = 3

// guardRedirect keeps a channel's credentials on the host they were sent to.
//
// Go drops Authorization and Cookie on a redirect to another host, but not
// x-api-key or a credential an override put in a header of its own: those
// followed the redirect wherever it pointed. A downgrade to plain HTTP is
// refused, since it would carry the rest of the request in the clear.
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
	// A streamed response must reach the client as it arrives, so the transport
	// is told not to buffer by requesting compression itself.
	transport.DisableCompression = true
	// The proxy decision is read per request rather than fixed at startup, so a
	// console edit takes effect without restarting. The transport keys pooled
	// connections by proxy, so toggling never reuses a connection dialed the
	// other way. When disabled, the environment variables keep their say, which
	// is what this transport inherited before the setting existed.
	transport.Proxy = func(req *http.Request) (*url.URL, error) {
		settings := runtime()
		if !settings.ProxyEnabled || strings.TrimSpace(settings.ProxyURL) == "" {
			return http.ProxyFromEnvironment(req)
		}
		return url.Parse(strings.TrimSpace(settings.ProxyURL))
	}
	// No ResponseHeaderTimeout: this transport is shared by every channel, so a
	// value here is a ceiling on all of them. Setting it to the default cut off
	// channels configured with a longer one, and did it in a way the caller
	// could not tell from a channel failing outright. Waiting for the response
	// headers is already bounded per attempt, against the channel's own timeout.
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxUpstreamRedirects {
				return fmt.Errorf("upstream redirected more than %d times", maxUpstreamRedirects)
			}
			return guardRedirect(req, via[0])
		},
		// Per-request deadlines carry the real timeout, because a streaming
		// response legitimately outlives any client-wide limit.
		Timeout: 0,
	}
}

// loadOrBootstrapAdminCredential resolves the credential this process will
// authenticate against, refusing configurations that would expose a known
// default beyond the local machine.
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
