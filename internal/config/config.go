// Package config 从 TOML 文件和环境变量加载 WildToken 的设置。
package config

import (
	"bufio"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

// Settings 是合并所有来源后的最终启动配置。
type Settings struct {
	// ResourcesDir 只由桌面启动器设置，下载来的配置文件设不了它。留空时沿用命令
	// 行版的做法，在工作目录里找资源。
	ResourcesDir string           `toml:"-"`
	Server       ServerSettings   `toml:"server"`
	Database     DatabaseSettings `toml:"database"`
	Logging      LoggingSettings  `toml:"logging"`
	Upstream     UpstreamSettings `toml:"upstream"`
	Admin        AdminSettings    `toml:"admin"`
	Themes       ThemeSettings    `toml:"themes"`
	Images       ImageSettings    `toml:"images"`
	Backup       BackupSettings   `toml:"backup"`
}

// ResourcePath 拼出只读应用资源的路径。
func (s Settings) ResourcePath(parts ...string) string {
	return filepath.Join(append([]string{s.ResourcesDir}, parts...)...)
}

// BackupSettings 设定每日的数据库备份。
type BackupSettings struct {
	// Dir 是存放备份的目录，留空则不备份。
	Dir string `toml:"dir"`
	// At 是每天备份的本地时间，格式为 HH:MM。
	At string `toml:"at"`
	// Keep 是保留的份数，从最新的留起。
	Keep int `toml:"keep"`
}

type ServerSettings struct {
	Host string `toml:"host"`
	Port uint16 `toml:"port"`
}

type DatabaseSettings struct {
	URL                          string `toml:"url"`
	MaxConnections               int    `toml:"max_connections"`
	SQLiteCacheSizeKiB           int64  `toml:"sqlite_cache_size_kib"`
	SQLiteStatementCacheCapacity int    `toml:"sqlite_statement_cache_capacity"`
	SQLiteMmapSizeBytes          int64  `toml:"sqlite_mmap_size_bytes"`
	IdleTimeoutSeconds           int64  `toml:"idle_timeout_seconds"`
	// EncryptionKey 是加密存储凭证用的密钥，凭证包括渠道 Key、令牌明文，以及
	// 额外请求头里的敏感值。留空则用数据库旁边的密钥文件，首次启动时生成。
	EncryptionKey string `toml:"encryption_key"`
}

type LoggingSettings struct {
	LogQueueCapacity int `toml:"log_queue_capacity"`
}

type UpstreamSettings struct {
	DefaultTimeoutSeconds float64 `toml:"default_timeout_seconds"`
}

type AdminSettings struct {
	Token string `toml:"token"`
	// ClientIPHeader 是 WildToken 放在反向代理后面时，带真实客户端地址的请求头，
	// 例如 `x-forwarded-for`。默认不设：这个头由调用方控制，没有代理覆写就信任
	// 它，每个调用方都能自选身份，甩掉自己的失败记录。
	ClientIPHeader string `toml:"client_ip_header"`
}

type ThemeSettings struct {
	Dir string `toml:"dir"`
}

// ImageSettings 指定生成的图片存在哪里。容量上限和开关都是运行时设置，只有位置
// 放在启动配置里，因为改位置就得搬文件。
type ImageSettings struct {
	Dir string `toml:"dir"`
}

// Default 返回默认设置，没有配置文件和环境变量覆盖时就用它。
func Default() Settings {
	return Settings{
		Server: ServerSettings{Host: "127.0.0.1", Port: 3100},
		Database: DatabaseSettings{
			URL:                          "sqlite:wildtoken.db?mode=rwc",
			MaxConnections:               3,
			SQLiteCacheSizeKiB:           2048,
			SQLiteStatementCacheCapacity: 32,
			SQLiteMmapSizeBytes:          0,
			IdleTimeoutSeconds:           60,
		},
		Logging:  LoggingSettings{LogQueueCapacity: 512},
		Upstream: UpstreamSettings{DefaultTimeoutSeconds: 300.0},
		Admin:    AdminSettings{Token: "change-me"},
		Themes:   ThemeSettings{Dir: "themes"},
		Images:   ImageSettings{Dir: "images"},
		Backup:   BackupSettings{Dir: "backups", At: "05:00", Keep: 10},
	}
}

// Load 依次读取 config/default.toml、config/<RUN_ENV>.toml、APP__* 环境变量和
// .env 的旧变量名，越靠后优先级越高。
func Load() (Settings, error) {
	loadDotEnv(".env")

	settings := Default()

	runEnv := os.Getenv("RUN_ENV")
	if runEnv == "" {
		runEnv = "development"
	}

	for _, name := range []string{"default", runEnv} {
		path := filepath.Join("config", name+".toml")
		if err := mergeTOMLFile(&settings, path); err != nil {
			return settings, err
		}
	}

	if err := applyEnvOverrides(&settings); err != nil {
		return settings, err
	}

	// 兼容 .env 的旧变量名。
	if token := os.Getenv("ADMIN_TOKEN"); token != "" {
		settings.Admin.Token = token
	}
	if url := os.Getenv("DATABASE_URL"); url != "" {
		settings.Database.URL = url
	}
	// faketoken 用的就是这个名字，同一个值两边都能用。
	if key := os.Getenv("ENCRYPTION_KEY"); key != "" {
		settings.Database.EncryptionKey = key
	}
	if dir := os.Getenv("WILDTOKEN_THEME_DIR"); dir != "" {
		settings.Themes.Dir = dir
	}
	if dir := os.Getenv("WILDTOKEN_IMAGE_DIR"); dir != "" {
		settings.Images.Dir = dir
	}
	if dir := os.Getenv("WILDTOKEN_BACKUP_DIR"); dir != "" {
		settings.Backup.Dir = dir
	}

	return settings, nil
}

func mergeTOMLFile(settings *Settings, path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read %s: %w", path, err)
	}
	if err := toml.Unmarshal(data, settings); err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	return nil
}

// envOverride 把一个 APP__SECTION__FIELD 变量对应到一个设置字段。
type envOverride struct {
	name  string
	apply func(*Settings, string) error
}

func applyEnvOverrides(settings *Settings) error {
	overrides := []envOverride{
		{"APP__SERVER__HOST", func(s *Settings, v string) error { s.Server.Host = v; return nil }},
		{"APP__SERVER__PORT", func(s *Settings, v string) error {
			port, err := strconv.ParseUint(v, 10, 16)
			if err != nil {
				return err
			}
			s.Server.Port = uint16(port)
			return nil
		}},
		{"APP__DATABASE__URL", func(s *Settings, v string) error { s.Database.URL = v; return nil }},
		{"APP__DATABASE__MAX_CONNECTIONS", func(s *Settings, v string) error {
			return parseInt(v, func(n int64) { s.Database.MaxConnections = int(n) })
		}},
		{"APP__DATABASE__SQLITE_CACHE_SIZE_KIB", func(s *Settings, v string) error {
			return parseInt(v, func(n int64) { s.Database.SQLiteCacheSizeKiB = n })
		}},
		{"APP__DATABASE__SQLITE_STATEMENT_CACHE_CAPACITY", func(s *Settings, v string) error {
			return parseInt(v, func(n int64) { s.Database.SQLiteStatementCacheCapacity = int(n) })
		}},
		{"APP__DATABASE__SQLITE_MMAP_SIZE_BYTES", func(s *Settings, v string) error {
			return parseInt(v, func(n int64) { s.Database.SQLiteMmapSizeBytes = n })
		}},
		{"APP__DATABASE__IDLE_TIMEOUT_SECONDS", func(s *Settings, v string) error {
			return parseInt(v, func(n int64) { s.Database.IdleTimeoutSeconds = n })
		}},
		{"APP__DATABASE__ENCRYPTION_KEY", func(s *Settings, v string) error { s.Database.EncryptionKey = v; return nil }},
		{"APP__LOGGING__LOG_QUEUE_CAPACITY", func(s *Settings, v string) error {
			return parseInt(v, func(n int64) { s.Logging.LogQueueCapacity = int(n) })
		}},
		{"APP__UPSTREAM__DEFAULT_TIMEOUT_SECONDS", func(s *Settings, v string) error {
			parsed, err := strconv.ParseFloat(v, 64)
			if err != nil {
				return err
			}
			s.Upstream.DefaultTimeoutSeconds = parsed
			return nil
		}},
		{"APP__ADMIN__TOKEN", func(s *Settings, v string) error { s.Admin.Token = v; return nil }},
		{"APP__ADMIN__CLIENT_IP_HEADER", func(s *Settings, v string) error { s.Admin.ClientIPHeader = v; return nil }},
		{"APP__THEMES__DIR", func(s *Settings, v string) error { s.Themes.Dir = v; return nil }},
		{"APP__IMAGES__DIR", func(s *Settings, v string) error { s.Images.Dir = v; return nil }},
		{"APP__BACKUP__DIR", func(s *Settings, v string) error { s.Backup.Dir = v; return nil }},
		{"APP__BACKUP__AT", func(s *Settings, v string) error { s.Backup.At = v; return nil }},
		{"APP__BACKUP__KEEP", func(s *Settings, v string) error {
			return parseInt(v, func(n int64) { s.Backup.Keep = int(n) })
		}},
	}

	for _, override := range overrides {
		value, ok := os.LookupEnv(override.name)
		if !ok {
			continue
		}
		if err := override.apply(settings, value); err != nil {
			return fmt.Errorf("invalid %s: %w", override.name, err)
		}
	}
	return nil
}

func parseInt(value string, assign func(int64)) error {
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return err
	}
	assign(parsed)
	return nil
}

// loadDotEnv 用 .env 文件补上没设的变量，不覆盖真实的环境变量，优先级与
// dotenvy 一致。
func loadDotEnv(path string) {
	file, err := os.Open(path)
	if err != nil {
		return
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		key, value, found := strings.Cut(line, "=")
		if !found {
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		if len(value) >= 2 && (value[0] == '"' && value[len(value)-1] == '"' ||
			value[0] == '\'' && value[len(value)-1] == '\'') {
			value = value[1 : len(value)-1]
		}
		if _, exists := os.LookupEnv(key); !exists {
			os.Setenv(key, value)
		}
	}
	if err := scanner.Err(); err != nil {
		// 扫描遇到第一个超出缓冲区的长行就停，文件剩下的部分悄无声息地跳过。某
		// 项设置没生效时，很难想到是前面隔了好几项的一个长行造成的。
		slog.Warn("stopped reading the env file early", "path", path, "error", err)
	}
}
